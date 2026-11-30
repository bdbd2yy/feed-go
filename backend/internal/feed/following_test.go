package feed

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"feedsystem_video_go/internal/account"
	appdb "feedsystem_video_go/internal/db"
	rediscache "feedsystem_video_go/internal/middleware/redis"
	"feedsystem_video_go/internal/social"
	"feedsystem_video_go/internal/video"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	mysqldrv "github.com/go-sql-driver/mysql"
	goredis "github.com/redis/go-redis/v9"
	gomysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func followingRequest(t *testing.T, h *FeedHandler, body string, authenticated bool) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/feed/listByFollowing", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if authenticated {
		c.Set("accountID", uint(7))
	}
	h.ListByFollowing(c)
	return w
}

func TestFollowingRejectsInvalidRequests(t *testing.T) {
	// A nil service ensures invalid requests are rejected before any database access.
	h := NewFeedHandler(nil)
	for _, body := range []string{
		`{"cursor":{"time":"2026-01-01T00:00:00Z"}}`,
		`{"cursor":{"id":102}}`,
		`{"cursor":{}}`,
		`{"cursor":{"time":"invalid","id":102}}`,
		`{"cursor":{"time":"2026-01-01T00:00:00Z","id":-1}}`,
		`{"latest_time":123}`,
		`{"latest_time":0}`,
		`{`,
	} {
		if w := followingRequest(t, h, body, true); w.Code != 400 {
			t.Fatalf("%s: status = %d, body = %s", body, w.Code, w.Body.String())
		}
	}
	if w := followingRequest(t, h, `{"limit":2}`, false); w.Code != 401 {
		t.Fatalf("unauthenticated status = %d", w.Code)
	}
}

// Creates only an isolated, temporary database; never migrates the application's database.
func openFollowingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN not set; real MySQL integration test")
	}
	cfg, err := mysqldrv.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("following_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE `" + name + "`"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE `" + name + "`"); err != nil {
			t.Errorf("cleanup test DB: %v", err)
		}
	})
	cfg.DBName = name
	db, err := gorm.Open(gomysql.Open(cfg.FormatDSN()), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := db.AutoMigrate(&account.Account{}, &video.Video{}, &video.Like{}, &social.Social{}); err != nil {
		t.Fatal(err)
	}
	// Preserve sub-millisecond precision to exercise JSON cursor round-trips.
	if err := db.Exec("ALTER TABLE videos MODIFY create_time DATETIME(6)").Error; err != nil {
		t.Fatal(err)
	}
	return db
}

func seedFollowingRelations(t *testing.T, db *gorm.DB, relations []social.Social) {
	t.Helper()
	accounts := []account.Account{
		{ID: 1, Username: "author-1"}, {ID: 2, Username: "author-2"},
		{ID: 7, Username: "viewer-7"}, {ID: 8, Username: "viewer-8"},
	}
	if err := db.Create(&accounts).Error; err != nil {
		t.Fatal(err)
	}
	repo := social.NewSocialRepository(db)
	for _, relation := range relations {
		if err := repo.Follow(context.Background(), &relation); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFollowingCounterBackfillAndWritesMySQL(t *testing.T) {
	db := openFollowingTestDB(t)
	if err := db.Exec("ALTER TABLE accounts DROP COLUMN follower_count").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO accounts(id, username) VALUES (1, 'author'), (7, 'viewer'), (8, 'viewer2')").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&social.Social{FollowerID: 7, VloggerID: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := appdb.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	repo := social.NewSocialRepository(db)
	checkCount := func(want int64) {
		t.Helper()
		got, err := repo.CountFollowers(ctx, 1)
		if err != nil || got != want {
			t.Fatalf("followers = %d, want %d, err = %v", got, want, err)
		}
	}
	checkCount(1)
	original := &social.Social{FollowerID: 7, VloggerID: 1}
	if err := repo.Follow(ctx, original); err == nil {
		t.Fatal("duplicate follow succeeded")
	}
	checkCount(1)

	missing := &social.Social{FollowerID: 7, VloggerID: 999}
	if err := repo.Follow(ctx, missing); err == nil {
		t.Fatal("follow with missing counter succeeded")
	}
	if exists, err := repo.IsFollowed(ctx, missing); err != nil || exists {
		t.Fatalf("relationship persisted after failed counter update: %t %v", exists, err)
	}

	second := &social.Social{FollowerID: 8, VloggerID: 1}
	if err := repo.Follow(ctx, second); err != nil {
		t.Fatal(err)
	}
	checkCount(2)
	var calls sync.WaitGroup
	for range 2 {
		calls.Add(1)
		go func() {
			defer calls.Done()
			if err := repo.Unfollow(ctx, second); err != nil {
				t.Error(err)
			}
		}()
	}
	calls.Wait()
	if err := appdb.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	checkCount(1)
	authors, err := NewFeedRepository(db).ListFollowingAuthors(ctx, 7)
	if err != nil || len(authors) != 1 || authors[0].ID != 1 || authors[0].FollowerCount != 1 {
		t.Fatalf("following authors = %+v, err = %v", authors, err)
	}
}

func TestFollowingPaginationMySQL(t *testing.T) {
	db := openFollowingTestDB(t)
	at := time.Date(2026, 1, 1, 10, 0, 0, 123456000, time.UTC)
	records := []video.Video{
		{ID: 102, AuthorID: 1, CreateTime: at},
		{ID: 101, AuthorID: 2, CreateTime: at},
		{ID: 200, AuthorID: 2, CreateTime: at.Add(-time.Minute)},
		{ID: 103, AuthorID: 1, CreateTime: at.Add(time.Microsecond)},
		{ID: 400, AuthorID: 3, CreateTime: at.Add(time.Hour)},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	relations := []social.Social{{FollowerID: 7, VloggerID: 1}, {FollowerID: 7, VloggerID: 2}}
	seedFollowingRelations(t, db, relations)
	h := NewFeedHandler(NewFeedService(NewFeedRepository(db), video.NewLikeRepository(db), nil))
	for _, limit := range []int{1, 2, 4, 10} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			var cursor *FollowingCursor
			var ids []uint
			for page := 0; page < 10; page++ {
				body, err := json.Marshal(ListByFollowingRequest{Limit: limit, Cursor: cursor})
				if err != nil {
					t.Fatal(err)
				}
				w := followingRequest(t, h, string(body), true)
				if w.Code != 200 {
					t.Fatalf("status = %d: %s", w.Code, w.Body.String())
				}
				var resp ListByFollowingResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				for _, v := range resp.VideoList {
					ids = append(ids, v.ID)
				}
				if !resp.HasMore {
					if resp.NextCursor != nil {
						t.Fatal("terminal page has a cursor")
					}
					break
				}
				if len(resp.VideoList) != limit || resp.NextCursor == nil {
					t.Fatal("invalid continuation")
				}
				if resp.NextCursor.ID != resp.VideoList[len(resp.VideoList)-1].ID {
					t.Fatal("cursor must reference last returned item")
				}
				cursor = resp.NextCursor
			}
			if want := []uint{103, 102, 101, 200}; !reflect.DeepEqual(ids, want) {
				t.Fatalf("IDs = %v, want %v", ids, want)
			}
		})
	}
	// An unknown viewer must never fall back to an unfiltered public feed.
	rows, err := NewFeedRepository(db).ListByFollowing(context.Background(), 10, 8, nil)
	if err != nil || len(rows) != 0 {
		t.Fatalf("no-follow viewer: rows=%v err=%v", rows, err)
	}
	svc := h.service
	if err := social.NewSocialRepository(db).Unfollow(context.Background(), &social.Social{FollowerID: 7, VloggerID: 1}); err != nil {
		t.Fatal(err)
	}
	resp, err := svc.ListByFollowing(context.Background(), 10, nil, 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range resp.VideoList {
		if v.Author.ID != 2 {
			t.Fatalf("unfollowed author's video returned: %d", v.ID)
		}
	}
	fresh := video.Video{ID: 500, AuthorID: 2, CreateTime: at.Add(time.Hour)}
	if err := db.Create(&fresh).Error; err != nil {
		t.Fatal(err)
	}
	resp, err = svc.ListByFollowing(context.Background(), 1, nil, 7)
	if err != nil || len(resp.VideoList) != 1 || resp.VideoList[0].ID != 500 {
		t.Fatalf("refresh must see newly published video: %+v, %v", resp, err)
	}
}

func TestFollowingBusyReturnsRetryableResponse(t *testing.T) {
	svc := NewFeedService(nil, nil, nil)
	for i := 0; i < cap(svc.followingReads); i++ {
		svc.followingReads <- struct{}{}
	}
	w := followingRequest(t, NewFeedHandler(svc), `{"limit":2}`, true)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("busy response: %d %s", w.Code, w.Body.String())
	}
}

func TestFollowingRequestTriggersOrdinaryInboxRebuild(t *testing.T) {
	db := openFollowingTestDB(t)
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer raw.Close()
	cache := rediscache.NewClient(raw, "test:")
	at := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)
	records := []video.Video{{ID: 1, AuthorID: 1, CreateTime: at}, {ID: 2, AuthorID: 2, CreateTime: at}}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	relations := []social.Social{{FollowerID: 7, VloggerID: 1}, {FollowerID: 7, VloggerID: 2}, {FollowerID: 8, VloggerID: 2}}
	seedFollowingRelations(t, db, relations)
	svc := NewFeedService(NewFeedRepository(db), video.NewLikeRepository(db), cache, 2)
	resp, err := svc.ListByFollowing(context.Background(), 10, nil, 7)
	if err != nil || len(resp.VideoList) != 2 {
		t.Fatalf("DB response: %+v %v", resp, err)
	}
	key := cache.Key("feed:inbox:%d", 7)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if ready, _ := cache.TouchInbox(context.Background(), key, time.Hour); ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request did not complete background rebuild")
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, err := raw.ZRevRange(context.Background(), key, 0, -1).Result()
	if err != nil || !reflect.DeepEqual(got, []string{rediscache.FollowingMember(at, 1)}) {
		t.Fatalf("ordinary inbox=%v err=%v", got, err)
	}
	// 等待后台清理完成，避免测试结束时关闭 Redis/数据库与任务交错。
	for len(svc.followingBuilds) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("background task did not exit")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHybridFollowingMatchesDatabase(t *testing.T) {
	db := openFollowingTestDB(t)
	mr := miniredis.RunT(t)
	raw := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer raw.Close()
	cache := rediscache.NewClient(raw, "test:")
	at := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC)
	var records []video.Video
	for i := uint(1); i <= 12; i++ {
		records = append(records, video.Video{ID: i, AuthorID: 1 + i%2, CreateTime: at.Add(time.Duration(i/2) * time.Microsecond)})
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	relations := []social.Social{{FollowerID: 7, VloggerID: 1}, {FollowerID: 7, VloggerID: 2}, {FollowerID: 8, VloggerID: 2}}
	seedFollowingRelations(t, db, relations)
	svc := NewFeedService(NewFeedRepository(db), video.NewLikeRepository(db), cache, 2)
	key := cache.Key("feed:inbox:%d", 7)
	token, ok, err := cache.BeginInboxRebuild(context.Background(), key, time.Second)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if err := svc.rebuildInbox(context.Background(), 7, key, token); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.cachedFollowingSource(context.Background(), key, []uint{1}, 3, nil); !ok {
		t.Fatal("ordinary source was not cache-readable")
	}
	// 第一次从作者数据库建立窗口，第二次实际读取作者 Redis 窗口。
	for pass := 0; pass < 2; pass++ {
		var cursor *FollowingCursor
		var got []uint
		for page := 0; page < 10; page++ {
			rows, err := svc.followingCandidates(context.Background(), 7, 3, cursor)
			if err != nil {
				t.Fatal(err)
			}
			more := len(rows) > 2
			if more {
				rows = rows[:2]
			}
			for _, v := range rows {
				got = append(got, v.ID)
			}
			if !more {
				break
			}
			last := rows[len(rows)-1]
			cursor = &FollowingCursor{Time: last.CreateTime, ID: last.ID}
		}
		want, err := svc.repo.ListByFollowing(context.Background(), 20, 7, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids := []uint{}
		for _, v := range want {
			ids = append(ids, v.ID)
		}
		if !reflect.DeepEqual(got, ids) {
			t.Fatalf("hybrid=%v database=%v", got, ids)
		}
	}
	if _, ok := svc.cachedFollowingSource(context.Background(), cache.Key("feed:user_videos:%d", 2), []uint{2}, 3, nil); !ok {
		t.Fatal("big V outbox not cache-readable")
	}
	// 关系变化后 scope 不匹配，必须回源，不能返回旧作者的缓存。
	if err := social.NewSocialRepository(db).Unfollow(context.Background(), &social.Social{FollowerID: 7, VloggerID: 1}); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.followingCandidates(context.Background(), 7, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range rows {
		if v.AuthorID != 2 {
			t.Fatal("unfollowed author returned")
		}
	}
	// Redis 故障时仍可按路回源，不返回空结果。
	mr.Close()
	rows, err = svc.followingCandidates(context.Background(), 7, 3, nil)
	if err != nil || len(rows) != 3 {
		t.Fatalf("redis fallback rows=%d err=%v", len(rows), err)
	}
}
