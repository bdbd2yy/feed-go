package redis

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

func TestFollowingIndexOrderingAndBounds(t *testing.T) {
	for _, name := range []string{"outbox", "inbox"} {
		t.Run(name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
			defer raw.Close()
			c := NewClient(raw, "")
			ctx := context.Background()
			appendIndex := func(member string, capacity int) error {
				if name == "inbox" {
					return c.AppendFollowingInboxes(ctx, []string{name}, member, capacity)
				}
				return c.AppendFollowingIndex(ctx, name, member, capacity)
			}

			at := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)
			old := FollowingMember(at, 9)
			sameTime := FollowingMember(at, 10)
			newest := FollowingMember(at.Add(time.Microsecond), 1)
			if err := appendIndex(old, 0); err == nil {
				t.Fatal("zero capacity accepted")
			}
			if err := appendIndex(old, 2); err != nil || mr.Exists(name) {
				t.Fatalf("append to missing index: exists=%v err=%v", mr.Exists(name), err)
			}

			token, ok, err := c.BeginInboxRebuild(ctx, name, time.Minute)
			if err != nil || !ok {
				t.Fatalf("begin rebuild: ok=%v err=%v", ok, err)
			}
			if err := appendIndex(sameTime, 2); err != nil {
				t.Fatal(err)
			}
			if got, err := raw.ZRange(ctx, name+":buffer", 0, -1).Result(); err != nil || !slices.Equal(got, []string{sameTime}) {
				t.Fatalf("buffer=%v err=%v", got, err)
			}
			if ok, err := c.FinishInboxRebuild(ctx, name, token, []string{old}, 2, time.Hour); err != nil || !ok {
				t.Fatalf("finish rebuild: ok=%v err=%v", ok, err)
			}
			if got, err := c.FollowingIndexPage(ctx, name, "", 2); err != nil || !slices.Equal(got, []string{sameTime, old}) {
				t.Fatalf("rebuilt index=%v err=%v", got, err)
			}

			mr.FastForward(time.Minute)
			before := mr.TTL(name)
			for _, member := range []string{newest, sameTime, newest} {
				if err := appendIndex(member, 2); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := c.FollowingIndexPage(ctx, name, "", 3); err != nil || !slices.Equal(got, []string{newest, sameTime}) {
				t.Fatalf("trimmed index=%v err=%v", got, err)
			}
			if ready, err := raw.Get(ctx, name+":ready").Result(); err != nil || ready != old {
				t.Fatalf("ready=%q err=%v", ready, err)
			}
			if mr.TTL(name) != before || mr.TTL(name+":ready") != before {
				t.Fatal("append extended index or ready TTL")
			}
			mr.FastForward(time.Hour)
			if err := appendIndex(old, 2); err != nil || mr.Exists(name) {
				t.Fatalf("append to expired index: exists=%v err=%v", mr.Exists(name), err)
			}

			if err := c.ZAdd(ctx, name, goredis.Z{Member: old}); err != nil {
				t.Fatal(err)
			}
			if err := appendIndex(newest, 2); err != nil {
				t.Fatal(err)
			}
			if got, err := c.FollowingIndexPage(ctx, name, "", 2); err != nil || !slices.Equal(got, []string{old}) {
				t.Fatalf("unready index=%v err=%v", got, err)
			}
			if err := raw.Del(ctx, name).Err(); err != nil {
				t.Fatal(err)
			}
			if err := raw.Set(ctx, name+":ready", "empty", time.Hour).Err(); err != nil {
				t.Fatal(err)
			}
			if err := appendIndex(newest, 2); err != nil {
				t.Fatal(err)
			}
			if mr.Exists(name) || mr.Exists(name+":ready") {
				t.Fatal("append should clear the empty marker and leave the main index to the read path")
			}
		})
	}
}

func TestFollowingIndexPage(t *testing.T) {
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer raw.Close()
	c := NewClient(raw, "")
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)
	newer := FollowingMember(at.Add(time.Microsecond), 1)
	members := []goredis.Z{{Member: newer}}
	for id := uint(2); id < 2000; id += 2 {
		members = append(members, goredis.Z{Member: FollowingMember(at, id)})
	}
	if err := c.ZAdd(ctx, "inbox", members...); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, before string
		want         []string
	}{
		{"first page", "", []string{newer, FollowingMember(at, 1998)}},
		{"exclusive same-time cursor", FollowingMember(at, 1000), []string{FollowingMember(at, 998), FollowingMember(at, 996)}},
		{"cursor from another source", FollowingMember(at, 1001), []string{FollowingMember(at, 1000), FollowingMember(at, 998)}},
		{"cutoff before oldest candidate", FollowingMember(at, 2), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.FollowingIndexPage(ctx, "inbox", tc.before, 2)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v, err = %v", got, tc.want, err)
			}
		})
	}
}

func TestInboxRebuildPreservesConcurrentFanout(t *testing.T) {
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer raw.Close()
	c := NewClient(raw, "")
	ctx := context.Background()
	key := "inbox"
	token, ok, err := c.BeginInboxRebuild(ctx, key, time.Second)
	if err != nil || !ok {
		t.Fatalf("begin: %v %v", ok, err)
	}
	if _, ok, err := c.BeginInboxRebuild(ctx, key, time.Second); err != nil || ok {
		t.Fatalf("duplicate rebuild: %v %v", ok, err)
	}
	// 没有正式 inbox 时，增量也必须进入临时区。
	if err := c.AppendFollowingInboxes(ctx, []string{key}, "D", 3); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.FinishInboxRebuild(ctx, key, token, []string{"A", "B", "C"}, 3, time.Hour); err != nil || !ok {
		t.Fatalf("finish: %v %v", ok, err)
	}
	got, err := raw.ZRevRange(ctx, key, 0, -1).Result()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"D", "C", "B"}) {
		t.Fatalf("concurrent index lost: %v", got)
	}
	if ready, err := c.TouchInbox(ctx, key, time.Hour); err != nil || !ready {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
	if err := c.AppendFollowingInboxes(ctx, []string{key}, "E", 3); err != nil {
		t.Fatal(err)
	}
	if ready, err := c.TouchInbox(ctx, key, time.Hour); err != nil || !ready {
		t.Fatalf("append should preserve readiness: ready=%v err=%v", ready, err)
	}
	if got, err := c.FollowingIndexPage(ctx, key, "", 3); err != nil || !slices.Equal(got, []string{"E", "D", "C"}) {
		t.Fatalf("trimmed inbox=%v err=%v", got, err)
	}
}

func TestInboxRebuildFencesExpiredTask(t *testing.T) {
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer raw.Close()
	c := NewClient(raw, "")
	ctx := context.Background()
	key := "inbox"
	old, _, _ := c.BeginInboxRebuild(ctx, key, time.Second)
	if err := c.AppendFollowingInboxes(ctx, []string{key}, "old", 3); err != nil {
		t.Fatal(err)
	}
	mr.FastForward(2 * time.Second)
	token, ok, err := c.BeginInboxRebuild(ctx, key, time.Second)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if ok, err := c.FinishInboxRebuild(ctx, key, old, []string{"stale"}, 3, time.Hour); err != nil || ok {
		t.Fatal("expired task published")
	}
	if err := c.AbortInboxRebuild(ctx, key, old); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.FinishInboxRebuild(ctx, key, token, nil, 3, time.Hour); err != nil || !ok {
		t.Fatal("old cleanup deleted new task")
	}
	if ready, err := c.TouchInbox(ctx, key, time.Hour); err != nil || !ready {
		t.Fatal("empty snapshot must be representable")
	}
	if mr.Exists(key) {
		t.Fatal("empty snapshot created data key")
	}
}

func TestFollowingPipelinePartialFailureAndReplay(t *testing.T) {
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer raw.Close()
	c := NewClient(raw, "")
	ctx := context.Background()
	for _, key := range []string{"first", "last"} {
		if err := c.ZAdd(ctx, key, goredis.Z{Member: "A"}); err != nil {
			t.Fatal(err)
		}
		if err := raw.Expire(ctx, key, time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
		if err := raw.Set(ctx, key+":ready", "A", time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := c.BeginInboxRebuild(ctx, "bad", time.Minute); err != nil || !ok {
		t.Fatalf("begin bad rebuild: ok=%v err=%v", ok, err)
	}
	if err := raw.Set(ctx, "bad:buffer", "wrong-type", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	token, ok, err := c.BeginInboxRebuild(ctx, "rebuilding", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	mr.FastForward(time.Second)
	before := mr.TTL("first")
	if err := c.ZAdd(ctx, "unready", goredis.Z{Member: "A"}); err != nil {
		t.Fatal(err)
	}
	keys := []string{"first", "bad", "last", "expired", "unready", "rebuilding"}
	if err := c.AppendFollowingInboxes(ctx, keys, "B", 2); err == nil {
		t.Fatal("pipeline must report a command failure")
	}
	// Pipeline 不回滚，坏命令之后的成员仍会执行。
	for _, key := range []string{"first", "last"} {
		if got, err := raw.ZRevRange(ctx, key, 0, -1).Result(); err != nil || !reflect.DeepEqual(got, []string{"B", "A"}) {
			t.Fatalf("%s=%v err=%v", key, got, err)
		}
		if got, err := raw.Get(ctx, key+":ready").Result(); err != nil || got != "A" {
			t.Fatalf("%s ready=%q err=%v", key, got, err)
		}
	}
	if mr.Exists("expired") {
		t.Fatal("pipeline revived inactive inbox")
	}
	if got, err := raw.ZRevRange(ctx, "unready", 0, -1).Result(); err != nil || !slices.Equal(got, []string{"A"}) {
		t.Fatalf("unready inbox=%v err=%v", got, err)
	}
	if mr.TTL("first") != before || mr.TTL("first:ready") != before {
		t.Fatal("pipeline extended reader TTL")
	}
	if err := raw.Del(ctx, "bad:buffer").Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendFollowingInboxes(ctx, keys, "B", 2); err != nil {
		t.Fatal(err)
	}
	if got, err := raw.ZRevRange(ctx, "rebuilding:buffer", 0, -1).Result(); err != nil || !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("replayed buffer=%v err=%v", got, err)
	}
	if err := c.AppendFollowingInboxes(ctx, keys, "C", 2); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendFollowingInboxes(ctx, keys, "D", 2); err != nil {
		t.Fatal(err)
	}
	if got, err := raw.ZRevRange(ctx, "rebuilding:buffer", 0, -1).Result(); err != nil || !reflect.DeepEqual(got, []string{"D", "C"}) {
		t.Fatalf("trimmed buffer=%v err=%v", got, err)
	}
	if ttl := mr.TTL("rebuilding:buffer"); ttl <= 0 || ttl != mr.TTL("rebuilding:building") {
		t.Fatalf("buffer TTL=%v", ttl)
	}
	if ok, err := c.FinishInboxRebuild(ctx, "rebuilding", token, []string{"A"}, 2, time.Hour); err != nil || !ok {
		t.Fatalf("finish rebuild: ok=%v err=%v", ok, err)
	}
	if got, err := raw.ZRevRange(ctx, "rebuilding", 0, -1).Result(); err != nil || !reflect.DeepEqual(got, []string{"D", "C"}) {
		t.Fatalf("rebuilt inbox=%v err=%v", got, err)
	}
}
