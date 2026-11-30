package video

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"feedsystem_video_go/internal/apierror"
	"feedsystem_video_go/internal/middleware/rabbitmq"
	rediscache "feedsystem_video_go/internal/middleware/redis"

	"gorm.io/gorm"
)

type VideoService struct {
	repo         *VideoRepository
	cache        *rediscache.Client
	cacheTTL     time.Duration
	popularityMQ *rabbitmq.PopularityMQ
}

const (
	// EmptyEntityMarker is the Redis value for an ID confirmed absent from MySQL.
	EmptyEntityMarker = "EMPTY_DB"
	EmptyEntityTTL    = 30 * time.Second
)

func NewVideoService(repo *VideoRepository, cache *rediscache.Client, popularityMQ *rabbitmq.PopularityMQ) *VideoService {
	return &VideoService{repo: repo, cache: cache, cacheTTL: 5 * time.Minute, popularityMQ: popularityMQ}
}

// Publish 验证视频元数据，在同一数据库事务中写视频、话题和发布事件。
func (vs *VideoService) Publish(ctx context.Context, video *Video) error {
	if video == nil {
		return errors.New("video is nil")
	}
	// 只发布元数据：文件已由上传接口保存，这里校验标题和文件访问地址。
	video.Title = strings.TrimSpace(video.Title)
	video.PlayURL = strings.TrimSpace(video.PlayURL)
	video.CoverURL = strings.TrimSpace(video.CoverURL)

	if video.Title == "" {
		return errors.New("title is required")
	}
	if video.PlayURL == "" {
		return errors.New("play url is required")
	}
	if video.CoverURL == "" {
		return errors.New("cover url is required")
	}

	//事务保证视频写入库和消息写入本地消息表的一致性
	// 这里 Transaction 里面传入函数的 *gorm.DB 参数取名为 tx 也是为了提示这是一个 transaction
	err := vs.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(video).Error; err != nil {
			return err
		}

		// 发布事件随视频一起提交，后续由 Outbox 轮询投递时间线消息。
		msg := OutboxMsg{
			VideoID:    video.ID,
			EventType:  "video_published",
			Status:     "pending",
			CreateTime: video.CreateTime,
		}

		if err := tx.Create(&msg).Error; err != nil {
			return err
		}

		// 从标题与描述提取去重后的 #话题，复用话题记录并创建视频关联。
		tags := ExtractTags(video.Title + " " + video.Description)
		for _, tagName := range tags {
			var tag Tag
			if err := tx.Where("name = ?", tagName).FirstOrCreate(&tag, Tag{Name: tagName}).Error; err != nil {
				return err
			}
			if err := tx.Create(&VideoTag{VideoID: video.ID, TagID: tag.ID}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if vs.cache != nil {
		opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 50*time.Millisecond)
		defer cancel()
		_ = vs.cache.DeleteIfValue(opCtx, vs.cache.Key("video:entity:%d", video.ID), EmptyEntityMarker)
	}
	return nil
}

// Delete 只允许视频作者删除作品，成功后清理共享 Redis 实体缓存。
func (vs *VideoService) Delete(ctx context.Context, id uint, authorID uint) error {
	video, err := vs.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if video == nil {
		return errors.New("video not found")
	}
	// authorID 是当前认证账户，不能仅凭客户端提供的视频 ID 授权删除。
	if video.AuthorID != authorID {
		return apierror.ErrUnauthorized
	}
	if err := vs.repo.DeleteVideo(ctx, id); err != nil {
		return err
	}
	// 清理详情与 Feed 共用的实体 key；Feed 本地缓存仍按原 TTL 过期。
	if vs.cache != nil {
		cacheKey := vs.cache.Key("video:entity:%d", id)
		_ = vs.cache.Del(context.Background(), cacheKey)
	}
	return nil
}

// ListByAuthorID 读取指定作者的作品；authorID 是账户 ID。
func (vs *VideoService) ListByAuthorID(ctx context.Context, authorID uint) ([]Video, error) {
	videos, err := vs.repo.ListByAuthorID(ctx, int64(authorID))
	if err != nil {
		return nil, err
	}
	return videos, nil
}

// GetDetail 优先读详情缓存，未命中时用短租约锁减轻热点视频的缓存击穿。
func (vs *VideoService) GetDetail(ctx context.Context, id uint) (*Video, error) {
	cacheKey := vs.cache.Key("video:entity:%d", id)

	// 每次缓存操作限制为 50ms；读失败或 JSON 损坏按未命中处理。
	getCached := func() (*Video, error) {
		opCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		b, err := vs.cache.GetBytes(opCtx, cacheKey)
		if err != nil {
			return nil, err
		}
		if string(b) == EmptyEntityMarker {
			return nil, gorm.ErrRecordNotFound
		}
		var cached Video
		if err := json.Unmarshal(b, &cached); err != nil {
			return nil, err
		}
		return &cached, nil
	}

	setCached := func(video *Video) {
		b, err := json.Marshal(video)
		if err != nil {
			return
		}
		opCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_ = vs.cache.SetBytes(opCtx, cacheKey, b, vs.cacheTTL)
	}

	loadFromDB := func() (*Video, error) {
		video, err := vs.repo.GetByID(ctx, id)
		if vs.cache != nil {
			switch {
			case err == nil:
				setCached(video)
			case errors.Is(err, gorm.ErrRecordNotFound):
				opCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
				_ = vs.cache.SetBytesNX(opCtx, cacheKey, []byte(EmptyEntityMarker), EmptyEntityTTL)
			}
		}
		return video, err
	}

	if vs.cache != nil {
		if v, err := getCached(); err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
			return v, err
		} else if rediscache.IsMiss(err) {
			// 锁只用于协调缓存回填，不用于业务授权；租约为 2 秒，解锁需匹配令牌。
			lockKey := "lock:" + cacheKey

			lockCtx, lockCancel := context.WithTimeout(ctx, 50*time.Millisecond)
			token, locked, lockErr := vs.cache.Lock(lockCtx, lockKey, 2*time.Second)
			lockCancel()

			// 抢到锁后再次查缓存，避免等待期间其他请求已完成回填造成重复 SQL。
			if lockErr == nil && locked {
				defer func() { _ = vs.cache.Unlock(context.Background(), lockKey, token) }()

				if v, err := getCached(); err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
					return v, err
				}

				return loadFromDB()
			}

			// 没拿到锁：等待别人回填缓存
			for i := 0; i < 5; i++ {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(20 * time.Millisecond):
				}
				if v, err := getCached(); err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
					return v, err
				}
			}
		}
	}

	// 缓存不可用或短暂等待后仍未命中，直接查数据库保证可读性。
	return loadFromDB()
}

// UpdateLikesCount 按绝对值覆盖点赞总数；与点赞动作中的 +1/-1 更新不同。
func (vs *VideoService) UpdateLikesCount(ctx context.Context, id uint, likesCount int64) error {
	if err := vs.repo.UpdateLikesCount(ctx, id, likesCount); err != nil {
		return err
	}
	if vs.cache != nil {
		opCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_ = vs.cache.Del(opCtx, vs.cache.Key("video:entity:%d", id))
		cancel()
	}
	return nil
}

// UpdatePopularity 先调整数据库累计热度，再通过 MQ 或直接写 Redis 更新分钟热榜。
func (vs *VideoService) UpdatePopularity(ctx context.Context, id uint, change int64) error {
	if err := vs.repo.UpdatePopularity(ctx, id, change); err != nil {
		return err
	}

	if vs.cache != nil {
		opCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_ = vs.cache.Del(opCtx, vs.cache.Key("video:entity:%d", id))
		cancel()
	}

	// MQ 成功表示热榜更新已交给异步 Worker，而不是 Redis 已经完成更新。
	if vs.popularityMQ != nil {
		if err := vs.popularityMQ.Update(ctx, id, change); err == nil {
			return nil
		}
	}

	// 消息投递不可用时直接更新当前分钟窗口，并失效详情缓存；缓存失败不回滚数据库。
	if vs.cache != nil {
		// 2) 热榜：写到“时间窗ZSET”，不要用 detail key
		now := time.Now().UTC().Truncate(time.Minute)
		windowKey := vs.cache.Key("hot:video:1m:%s", now.Format("200601021504"))
		member := strconv.FormatUint(uint64(id), 10)

		opCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		_ = vs.cache.ZincrBy(opCtx, windowKey, member, float64(change))
		_ = vs.cache.Expire(opCtx, windowKey, 2*time.Hour)
	}
	return nil
}
