package worker

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	rediscache "feedsystem_video_go/internal/middleware/redis"
	"feedsystem_video_go/internal/video"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type fakeFanoutRepo struct {
	v         video.Video
	count     int64
	followers []uint
	err       error
	pages     int
	failAfter uint
}

func (r *fakeFanoutRepo) video(context.Context, uint) (*video.Video, error)  { return &r.v, r.err }
func (r *fakeFanoutRepo) followerCount(context.Context, uint) (int64, error) { return r.count, nil }
func (r *fakeFanoutRepo) followersAfter(_ context.Context, _ uint, after uint, limit int) ([]uint, error) {
	r.pages++
	if r.failAfter != 0 && after >= r.failAfter {
		return nil, errors.New("temporary DB failure")
	}
	ids := []uint{}
	for _, id := range r.followers {
		if id > after && len(ids) < limit {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func TestFanoutRoutingAndTTL(t *testing.T) {
	ctx := context.Background()
	for _, big := range []bool{false, true} {
		name := "ordinary"
		if big {
			name = "bigv_at_threshold"
		}
		t.Run(name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = raw.Close() })
			cache := rediscache.NewClient(raw, "test:")
			repo := &fakeFanoutRepo{v: video.Video{ID: 101, AuthorID: 1, CreateTime: time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)}, count: 2, followers: []uint{7, 8}}
			threshold := int64(3)
			if big {
				threshold = 2
			}
			w := NewFanoutWorker(nil, cache, threshold)
			w.repo = repo
			w.capacity = 2
			inbox := cache.Key("feed:inbox:%d", 7)
			outbox := cache.Key("feed:user_videos:%d", 1)
			old := rediscache.FollowingMember(repo.v.CreateTime.Add(-time.Hour), 1)
			for _, key := range []string{inbox, outbox} {
				token, ok, err := cache.BeginInboxRebuild(ctx, key, time.Second)
				if err != nil || !ok {
					t.Fatalf("begin rebuild: ok=%v err=%v", ok, err)
				}
				if ok, err := cache.FinishInboxRebuild(ctx, key, token, []string{old}, 2, time.Hour); err != nil || !ok {
					t.Fatalf("finish rebuild: ok=%v err=%v", ok, err)
				}
			}
			mr.FastForward(time.Minute)
			before := mr.TTL(inbox)
			for i := 0; i < 2; i++ {
				if err := w.ProcessVideo(ctx, 101); err != nil {
					t.Fatal(err)
				}
			}
			member := rediscache.FollowingMember(repo.v.CreateTime, 101)
			out, err := raw.ZRevRange(ctx, outbox, 0, -1).Result()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(out, []string{member, old}) {
				t.Fatalf("outbox=%v", out)
			}
			got, err := raw.ZRevRange(ctx, inbox, 0, -1).Result()
			want := []string{old}
			if !big {
				want = []string{member, old}
			}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("inbox=%v want=%v err=%v", got, want, err)
			}
			if ready, err := raw.Get(ctx, inbox+":ready").Result(); err != nil || ready != old {
				t.Fatalf("inbox ready=%q err=%v", ready, err)
			}
			if mr.TTL(inbox) != before {
				t.Fatal("publishing extended reader inactivity TTL")
			}
			if mr.Exists(cache.Key("feed:inbox:%d", 8)) {
				t.Fatal("publishing created an inactive reader inbox")
			}
			if big && repo.pages != 0 {
				t.Fatal("big V enumerated followers")
			}
			if ttl := mr.TTL(outbox); ttl != before {
				t.Fatalf("outbox TTL=%s", ttl)
			}
		})
	}
}

func TestFanoutPartialFailureAndReplayWithEmptyInboxes(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = raw.Close() })
	cache := rediscache.NewClient(raw, "test:")
	repo := &fakeFanoutRepo{v: video.Video{ID: 9, AuthorID: 1, CreateTime: time.Now()}, count: 201, failAfter: 100}
	for i := uint(1); i <= 201; i++ {
		repo.followers = append(repo.followers, i)
	}
	first := cache.Key("feed:inbox:%d", 1)
	last := cache.Key("feed:inbox:%d", 201)
	for _, key := range []string{first, last} {
		if err := raw.Set(ctx, key+":ready", "empty", time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
	}
	w := NewFanoutWorker(nil, cache, 1000)
	w.repo = repo
	if err := w.ProcessVideo(ctx, 9); err == nil {
		t.Fatal("partial batch failure must propagate for Nack")
	}
	if mr.Exists(first+":ready") || !mr.Exists(last+":ready") {
		t.Fatal("only the completed batch should have cleared its empty marker")
	}
	repo.failAfter = 0
	if err := w.ProcessVideo(ctx, 9); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{first, last} {
		if mr.Exists(key) || mr.Exists(key+":ready") {
			t.Fatalf("replay left inbox data or ready marker for %s", key)
		}
	}
	repo.err = gorm.ErrRecordNotFound
	if err := w.ProcessVideo(ctx, 9); err != nil {
		t.Fatal("deleted video should not retry forever")
	}
	if err := w.ProcessVideo(ctx, 0); err == nil {
		t.Fatal("zero video ID accepted")
	}
}
