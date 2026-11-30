package feed

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	rediscache "feedsystem_video_go/internal/middleware/redis"
	"feedsystem_video_go/internal/video"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	goredis "github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func entityTestRedis(t *testing.T) (*miniredis.Miniredis, *goredis.Client, *rediscache.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = raw.Close() })
	return mr, raw, rediscache.NewClient(raw, "test:")
}

func TestEntityCacheNegativeHitWithoutDatabase(t *testing.T) {
	_, raw, cache := entityTestRedis(t)
	ctx := context.Background()
	for key, value := range map[string]string{
		"test:video:entity:1": `{"id":1}`,
		"test:video:entity:2": video.EmptyEntityMarker,
		"test:video:entity:3": `{"id":3}`,
	} {
		if err := raw.Set(ctx, key, value, video.EmptyEntityTTL).Err(); err != nil {
			t.Fatal(err)
		}
	}

	// Neither service has a repository. All IDs must resolve from Redis.
	feed := NewFeedService(nil, nil, cache)
	got, err := feed.GetVideoByIDs(ctx, []uint{3, 2, 1, 2})
	if err != nil || len(got) != 2 || got[0].ID != 3 || got[1].ID != 1 {
		t.Fatalf("Feed returned %v, %v", got, err)
	}
	if _, found := feed.localcache.Get("test:video:entity:2"); found {
		t.Fatal("negative marker was stored in L1")
	}
	assertDetailNotFound(t, video.NewVideoService(nil, cache, nil))
}

func assertDetailNotFound(t *testing.T, detail *video.VideoService) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/video/getDetail", strings.NewReader(`{"id":2}`))
	video.NewVideoHandler(detail, nil).GetDetail(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("detail status = %d, body = %s", w.Code, w.Body.String())
	}
}

func TestEntityCacheNegativeRoundTripMySQL(t *testing.T) {
	db := openFollowingTestDB(t)
	mr, _, cache := entityTestRedis(t)
	var queries atomic.Int32
	if err := db.Callback().Query().Before("gorm:query").Register("test:count_queries", func(*gorm.DB) {
		queries.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	detail := video.NewVideoService(video.NewVideoRepository(db), cache, nil)
	feed := NewFeedService(NewFeedRepository(db), nil, cache)
	assertFeedEmpty := func() {
		t.Helper()
		got, err := feed.GetVideoByIDs(context.Background(), []uint{2})
		if err != nil || len(got) != 0 {
			t.Fatalf("Feed returned %v, %v", got, err)
		}
	}

	assertDetailNotFound(t, detail)
	assertDetailNotFound(t, detail)
	assertFeedEmpty()
	if got := queries.Load(); got != 1 {
		t.Fatalf("queries after detail fill = %d, want 1", got)
	}
	key := cache.Key("video:entity:%d", 2)
	if got := mr.TTL(key); got != video.EmptyEntityTTL {
		t.Fatalf("negative TTL = %s, want %s", got, video.EmptyEntityTTL)
	}

	mr.FastForward(video.EmptyEntityTTL)
	assertFeedEmpty()
	assertDetailNotFound(t, detail)
	if got := queries.Load(); got != 2 {
		t.Fatalf("queries after Feed fill = %d, want 2", got)
	}
}

func TestEntityCacheDatabaseErrorMySQL(t *testing.T) {
	db := openFollowingTestDB(t)
	mr, _, cache := entityTestRedis(t)
	dbErr := errors.New("query failed")
	if err := db.Callback().Query().Before("gorm:query").Register("test:query_error", func(tx *gorm.DB) {
		_ = tx.AddError(dbErr)
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	detail := video.NewVideoService(video.NewVideoRepository(db), cache, nil)
	if _, err := detail.GetDetail(ctx, 2); !errors.Is(err, dbErr) {
		t.Fatalf("detail error = %v", err)
	}
	if mr.Exists(cache.Key("video:entity:%d", 2)) {
		t.Fatal("detail cached a database error")
	}
	feed := NewFeedService(NewFeedRepository(db), nil, cache)
	if got, err := feed.GetVideoByIDs(ctx, []uint{2}); err != nil || len(got) != 0 {
		t.Fatalf("Feed returned %v, %v", got, err)
	}
	if mr.Exists(cache.Key("video:entity:%d", 2)) {
		t.Fatal("Feed cached a database error")
	}
}

func TestEntityCacheLateNegativeFillMySQL(t *testing.T) {
	db := openFollowingTestDB(t)
	for _, path := range []string{"detail", "feed"} {
		t.Run(path, func(t *testing.T) {
			_, raw, cache := entityTestRedis(t)
			ctx := context.Background()
			key := cache.Key("video:entity:%d", 2)
			const cachedVideo = `{"id":2,"title":"published"}`
			// Model a positive fill arriving after the SQL query and before negative writeback.
			if err := db.Callback().Query().After("gorm:query").Register("test:positive_fill", func(tx *gorm.DB) {
				if err := raw.Set(ctx, key, cachedVideo, video.EmptyEntityTTL).Err(); err != nil {
					_ = tx.AddError(err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove("test:positive_fill") })

			if path == "detail" {
				assertDetailNotFound(t, video.NewVideoService(video.NewVideoRepository(db), cache, nil))
			} else {
				feed := NewFeedService(NewFeedRepository(db), nil, cache)
				if got, err := feed.GetVideoByIDs(ctx, []uint{2}); err != nil || len(got) != 0 {
					t.Fatalf("Feed returned %v, %v", got, err)
				}
			}
			if got, err := raw.Get(ctx, key).Result(); err != nil || got != cachedVideo {
				t.Fatalf("cached video = %q, %v", got, err)
			}
		})
	}
}

func TestEntityCachePublishMySQL(t *testing.T) {
	db := openFollowingTestDB(t)
	if err := db.AutoMigrate(&video.OutboxMsg{}); err != nil {
		t.Fatal(err)
	}
	mr, raw, cache := entityTestRedis(t)
	ctx := context.Background()
	detail := video.NewVideoService(video.NewVideoRepository(db), cache, nil)
	for _, tc := range []struct {
		id    uint
		value string
	}{
		{2, video.EmptyEntityMarker},
		{3, `{"id":3,"title":"already cached"}`},
	} {
		key := cache.Key("video:entity:%d", tc.id)
		if err := raw.Set(ctx, key, tc.value, video.EmptyEntityTTL).Err(); err != nil {
			t.Fatal(err)
		}
		if err := detail.Publish(ctx, &video.Video{ID: tc.id, Title: "published", PlayURL: "/video", CoverURL: "/cover"}); err != nil {
			t.Fatal(err)
		}
		if tc.value == video.EmptyEntityMarker {
			if mr.Exists(key) {
				t.Fatal("publish left a negative marker")
			}
			if got, err := detail.GetDetail(ctx, tc.id); err != nil || got == nil || got.ID != tc.id {
				t.Fatalf("published detail = %v, %v", got, err)
			}
		} else if got, err := raw.Get(ctx, key).Result(); err != nil || got != tc.value {
			t.Fatalf("publish changed existing cached video: %q, %v", got, err)
		}
	}
}
