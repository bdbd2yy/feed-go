package redis

import (
	"context"
	"errors"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// FollowingMember 使用固定宽度 UTC 时间和 ID，令字典序与复合游标顺序一致。
// 全部 score 为 0，避免毫秒 score 丢精度或相同时间下按非补零 ID 排错。
func FollowingMember(at time.Time, id uint) string {
	return fmt.Sprintf("%s:%020d", at.UTC().Format("20060102150405.000000000"), id)
}

// FollowingIndexPage reads a bounded page from an equal-score index. The
// optional boundary is a FollowingMember and need not exist in this source.
func (c *Client) FollowingIndexPage(ctx context.Context, key, before string, limit int) ([]string, error) {
	if c == nil || c.rdb == nil {
		return nil, errors.New("redis client not initialized")
	}
	if limit <= 0 {
		return nil, errors.New("invalid following page limit")
	}
	max := "+"
	if before != "" {
		max = "(" + before
	}
	return c.rdb.ZRangeArgs(ctx, goredis.ZRangeArgs{
		Key: key, Start: "-", Stop: max, ByLex: true, Rev: true, Count: int64(limit),
	}).Result()
}

const appendFollowingLua = `
if redis.call('EXISTS', KEYS[1]) == 1 then
 redis.call('ZADD', KEYS[2], 0, ARGV[1])
 redis.call('ZREMRANGEBYRANK', KEYS[2], 0, -tonumber(ARGV[2])-1)
 redis.call('PEXPIRE', KEYS[2], redis.call('PTTL', KEYS[1]))
end
local ready = redis.call('GET', KEYS[3])
if ready == 'empty' then
 redis.call('DEL', KEYS[3])
elseif ready and redis.call('EXISTS', KEYS[4]) == 1 then
 redis.call('ZADD', KEYS[4], 0, ARGV[1])
 redis.call('ZREMRANGEBYRANK', KEYS[4], 0, -tonumber(ARGV[2])-1)
end
return 1
`

var appendFollowingScript = goredis.NewScript(appendFollowingLua)

// AppendFollowingIndex 增量更新已就绪的索引，重建期间也把增量写入临时区。
func (c *Client) AppendFollowingIndex(ctx context.Context, key, member string, capacity int) error {
	if c == nil || c.rdb == nil {
		return errors.New("redis client not initialized")
	}
	if capacity <= 0 {
		return errors.New("invalid following index capacity")
	}
	return appendFollowingScript.Run(ctx, c.rdb, followingAppendKeys(key), member, capacity).Err()
}

func followingAppendKeys(key string) []string {
	return []string{key + ":building", key + ":buffer", key + ":ready", key}
}

// 重建租约与临时增量区共用固定后缀。所有切换与发布路由均由 Lua 原子协调。
var beginInboxRebuild = goredis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
redis.call('DEL', KEYS[2])
return 1
`)
var finishInboxRebuild = goredis.NewScript(`
if redis.call('GET', KEYS[2]) ~= ARGV[1] then return 0 end
for i=4,#ARGV do redis.call('ZADD', KEYS[3], 0, ARGV[i]) end
redis.call('ZREMRANGEBYRANK', KEYS[3], 0, -tonumber(ARGV[2])-1)
redis.call('DEL', KEYS[1])
local tail = redis.call('ZRANGE', KEYS[3], 0, 0)
local bound = 'empty'
if #tail > 0 then
 redis.call('RENAME', KEYS[3], KEYS[1])
 redis.call('PEXPIRE', KEYS[1], ARGV[3])
 bound = tail[1]
end
redis.call('SET', KEYS[4], bound, 'PX', ARGV[3])
redis.call('DEL', KEYS[2])
return 1
`)
var abortInboxRebuild = goredis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1], KEYS[2])
return 1
`)

func (c *Client) BeginInboxRebuild(ctx context.Context, key string, lease time.Duration) (string, bool, error) {
	if c == nil || c.rdb == nil {
		return "", false, errors.New("redis client not initialized")
	}
	token, err := randToken(16)
	if err != nil {
		return "", false, err
	}
	n, err := beginInboxRebuild.Run(ctx, c.rdb, []string{key + ":building", key + ":buffer"}, token, lease.Milliseconds()).Int()
	return token, n == 1, err
}

// FinishInboxRebuild 合并查询快照与期间分发的新索引。租约过期的旧任务不能发布结果。
// 元数据只记录已建立窗口的下界，不承诺关注变化/身份迁移后的完整性；读取接入另行验证。
func (c *Client) FinishInboxRebuild(ctx context.Context, key, token string, members []string, capacity int, ttl time.Duration) (bool, error) {
	args := []any{token, capacity, ttl.Milliseconds()}
	for _, m := range members {
		args = append(args, m)
	}
	n, err := finishInboxRebuild.Run(ctx, c.rdb, []string{key, key + ":building", key + ":buffer", key + ":ready"}, args...).Int()
	return n == 1, err
}
func (c *Client) AbortInboxRebuild(ctx context.Context, key, token string) error {
	return abortInboxRebuild.Run(ctx, c.rdb, []string{key + ":building", key + ":buffer"}, token).Err()
}

// TouchInbox 仅由访问请求续期，不由发布事件续期。ready 缺失则触发重建。
func (c *Client) TouchInbox(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	script := goredis.NewScript(`
local bound = redis.call('GET', KEYS[2])
if not bound then return 0 end
if bound ~= 'empty' and redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
redis.call('PEXPIRE', KEYS[1], ARGV[1])
redis.call('PEXPIRE', KEYS[2], ARGV[1])
return 1
`)
	n, err := script.Run(ctx, c.rdb, []string{key, key + ":ready"}, ttl.Milliseconds()).Int()
	return n == 1, err
}

// AppendFollowingInboxes 更新已就绪的收件箱并保留其 TTL。
// 重建期间仍保存增量；已标记为空的窗口收到新作品后交由读侧重建。
// Pipeline 批量发送独立 Lua 命令，任一命令失败时，其余命令可能已成功。
// 直接 EVAL 避免 Pipeline 中 Script.Run 的 NOSCRIPT 回退无法在执行前判断。
func (c *Client) AppendFollowingInboxes(ctx context.Context, keys []string, member string, capacity int) error {
	if c == nil || c.rdb == nil {
		return errors.New("redis client not initialized")
	}
	if capacity <= 0 {
		return errors.New("invalid following index capacity")
	}
	if len(keys) == 0 {
		return nil
	}
	_, err := c.rdb.Pipelined(ctx, func(pipe goredis.Pipeliner) error {
		for _, key := range keys {
			pipe.Eval(ctx, appendFollowingLua, followingAppendKeys(key), member, capacity)
		}
		return nil
	})
	return err
}
