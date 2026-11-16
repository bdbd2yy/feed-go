package account

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	rediscache "feedsystem_video_go/internal/middleware/redis"
	"github.com/alicebob/miniredis/v2"
	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	gomysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func openTestAccountDB(t *testing.T) *gorm.DB {
	t.Helper()

	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN not set")
	}
	cfg, err := mysqldrv.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse TEST_MYSQL_DSN: %v", err)
	}

	adminCfg := cfg.Clone()
	adminCfg.DBName = ""
	admin, err := sql.Open("mysql", adminCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open mysql admin connection: %v", err)
	}
	if err := admin.Ping(); err != nil {
		_ = admin.Close()
		t.Fatalf("ping mysql: %v", err)
	}

	dbName := fmt.Sprintf("account_refresh_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE `" + dbName + "` CHARACTER SET utf8mb4"); err != nil {
		_ = admin.Close()
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE `" + dbName + "`"); err != nil {
			t.Logf("drop test database %s: %v", dbName, err)
		}
		_ = admin.Close()
	})

	dbCfg := cfg.Clone()
	dbCfg.DBName = dbName
	db, err := gorm.Open(gomysql.Open(dbCfg.FormatDSN()), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := db.AutoMigrate(&Account{}); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	return db
}

func TestRefreshRejectsLegacyCredential(t *testing.T) {
	db := openTestAccountDB(t)
	account := &Account{Username: "legacy", Token: "old-access", RefreshToken: "legacy-refresh"}
	if err := db.Create(account).Error; err != nil {
		t.Fatal(err)
	}
	service := NewAccountService(NewAccountRepository(db), nil)
	if token, _, _, err := service.RefreshAccessToken(context.Background(), account.RefreshToken); err == nil || token != "" {
		t.Fatal("legacy refresh credential without a persistent expiry was accepted")
	}
}

func TestRefreshExpiryAcrossCachePaths(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, path := range []string{"hit", "miss", "unavailable", "nil"} {
		for _, lifetime := range []string{"valid", "boundary", "expired", "legacy", "replaced"} {
			t.Run(path+"/"+lifetime, func(t *testing.T) {
				deadline := now.Add(time.Hour)
				switch lifetime {
				case "boundary":
					deadline = now
				case "expired":
					deadline = now.Add(-time.Hour)
				}
				a := &Account{Username: path + "-" + lifetime, Token: "old-access", RefreshToken: path + "-" + lifetime, RefreshTokenExpiresAt: &deadline}
				if lifetime == "legacy" {
					a.RefreshTokenExpiresAt = nil
				}
				if err := db.Create(a).Error; err != nil {
					t.Fatal(err)
				}
				supplied := a.RefreshToken
				if lifetime == "replaced" {
					supplied = "stale-" + supplied
				}
				var cache *rediscache.Client
				var server *miniredis.Miniredis
				if path != "nil" {
					server = miniredis.RunT(t)
					rdb := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
					t.Cleanup(func() { _ = rdb.Close() })
					cache = rediscache.NewClient(rdb, "test:")
					if path == "hit" {
						server.Set(cache.Key("refresh:%s", supplied), fmt.Sprint(a.ID))
					}
					server.Set(cache.Key("account:%d", a.ID), "stale-access")
					if path == "unavailable" {
						server.Close()
					}
				}
				service := NewAccountService(NewAccountRepository(db), cache)
				service.now = func() time.Time { return now }
				service.accountRepository.now = service.now
				token, id, username, err := service.RefreshAccessToken(ctx, supplied)
				if lifetime != "valid" {
					if !errors.Is(err, ErrInvalidRefreshToken) || token != "" {
						t.Fatalf("refresh should fail, got err=%v", err)
					}
				} else {
					if err != nil || token == "" || id != a.ID || username != a.Username {
						t.Fatalf("refresh failed: %v", err)
					}
					if path == "hit" || path == "miss" {
						got, err := server.Get(cache.Key("account:%d", a.ID))
						if err != nil || got != token {
							t.Fatal("new access token not cached")
						}
						for key, want := range map[string]string{
							cache.Key("account:%d:refresh", a.ID): supplied,
							cache.Key("refresh:%s", supplied):     fmt.Sprint(a.ID),
						} {
							got, err := server.Get(key)
							if err != nil || got != want || server.TTL(key) != 7*24*time.Hour {
								t.Fatalf("refresh cache not renewed: key=%s ttl=%s err=%v", key, server.TTL(key), err)
							}
						}
					}
					// 同一秒的 JWT 可相同，重复刷新仍应成功。
					if _, _, _, err := service.RefreshAccessToken(ctx, supplied); err != nil {
						t.Fatal(err)
					}
				}
				stored, err := service.FindByID(ctx, a.ID)
				if err != nil {
					t.Fatal(err)
				}
				if lifetime == "legacy" {
					if stored.RefreshTokenExpiresAt != nil {
						t.Fatal("legacy expiry was granted")
					}
				} else if lifetime == "valid" {
					if !stored.RefreshTokenExpiresAt.Equal(now.Add(7*24*time.Hour)) || stored.RefreshToken != supplied {
						t.Fatal("successful refresh did not renew the same credential for seven days")
					}
				} else if !stored.RefreshTokenExpiresAt.Equal(deadline) {
					t.Fatal("rejected refresh changed expiry")
				}
				if lifetime != "valid" && stored.Token != "old-access" {
					t.Fatal("rejected refresh changed access token")
				}
			})
		}
	}
}

func TestLoginRenameLogoutSessionLifetime(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	repo := NewAccountRepository(db)
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	cache := rediscache.NewClient(rdb, "test:")
	service := NewAccountService(repo, cache)
	now := time.Now().UTC().Truncate(time.Millisecond)
	clockCalls := 0
	service.now = func() time.Time {
		clockCalls++
		if clockCalls == 1 {
			return now
		}
		return now.Add(time.Hour)
	}
	a := &Account{Username: "login", Password: "test-password"}
	if err := service.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	access, refresh, err := service.Login(ctx, a.Username, "test-password")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := repo.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := now.Add(7 * 24 * time.Hour)
	if stored.Token != access || stored.RefreshToken != refresh || stored.RefreshTokenExpiresAt == nil || !stored.RefreshTokenExpiresAt.Equal(deadline) {
		t.Fatal("login did not persist credentials and seven-day deadline together")
	}
	for _, key := range []string{cache.Key("account:%d:refresh", a.ID), cache.Key("refresh:%s", refresh)} {
		if server.TTL(key) != 7*24*time.Hour-time.Hour {
			t.Fatalf("unexpected refresh cache TTL: %s", server.TTL(key))
		}
	}
	if _, err := service.Rename(ctx, a.ID, "renamed"); err != nil {
		t.Fatal(err)
	}
	stored, err = repo.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.RefreshTokenExpiresAt.Equal(deadline) || stored.RefreshToken != refresh {
		t.Fatal("rename changed refresh lifetime")
	}
	// 即使访问令牌已清空，且 Redis 删除失败，退出仍须清除刷新资格。
	if err := db.Model(&Account{}).Where("id = ?", a.ID).Update("token", "").Error; err != nil {
		t.Fatal(err)
	}
	server.Close()
	if err := service.Logout(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	stored, err = repo.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Token != "" || stored.RefreshToken != "" || stored.RefreshTokenExpiresAt != nil {
		t.Fatal("logout left refresh credentials behind")
	}
	if _, _, _, err := service.RefreshAccessToken(ctx, refresh); !errors.Is(err, ErrInvalidRefreshToken) {
		t.Fatalf("logged-out refresh: %v", err)
	}
}

func TestRefreshPersistenceRechecksCurrentSession(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	repo := NewAccountRepository(db)
	for _, action := range []string{"logout", "login", "expire", "legacy"} {
		t.Run(action, func(t *testing.T) {
			deadline := time.Now().Add(time.Hour)
			a := &Account{Username: action, Token: "original", RefreshToken: action, RefreshTokenExpiresAt: &deadline}
			if err := db.Create(a).Error; err != nil {
				t.Fatal(err)
			}
			// 模拟服务已读出有效凭证，但在最终持久化前会话被更改。
			snapshot, err := repo.FindByID(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantToken := "original"
			switch action {
			case "logout":
				err = repo.Logout(ctx, a.ID)
				wantToken = ""
			case "login":
				err = repo.Login(ctx, a.ID, "new-login", "new-refresh", deadline)
				wantToken = "new-login"
			case "expire":
				err = db.Model(&Account{}).Where("id = ?", a.ID).Update("refresh_token_expires_at", time.Now().Add(-time.Hour)).Error
			case "legacy":
				err = db.Model(&Account{}).Where("id = ?", a.ID).Update("refresh_token_expires_at", nil).Error
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repo.RefreshToken(ctx, a.ID, snapshot.RefreshToken, "stale-request"); !errors.Is(err, ErrInvalidRefreshToken) {
				t.Fatalf("stale write accepted: %v", err)
			}
			stored, err := repo.FindByID(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Token != wantToken {
				t.Fatal("stale refresh overwrote current session")
			}
		})
	}
}

func TestRefreshExpiryCrossedBeforePersistence(t *testing.T) {
	db := openTestAccountDB(t)
	deadline := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	a := &Account{Username: "crossed", Token: "original", RefreshToken: "crossed", RefreshTokenExpiresAt: &deadline}
	if err := db.Create(a).Error; err != nil {
		t.Fatal(err)
	}
	service := NewAccountService(NewAccountRepository(db), nil)
	// 服务预检在期限前；仓储使用取得行锁后的真实时间，期限已过。
	service.now = func() time.Time { return deadline.Add(-time.Second) }
	if _, _, _, err := service.RefreshAccessToken(context.Background(), a.RefreshToken); !errors.Is(err, ErrInvalidRefreshToken) {
		t.Fatalf("expiry crossed before persistence was accepted: %v", err)
	}
}

func TestAccountJSONHidesSession(t *testing.T) {
	deadline := time.Now()
	b, err := json.Marshal(Account{ID: 1, Username: "public", Password: "secret", Token: "access", RefreshToken: "refresh", RefreshTokenExpiresAt: &deadline})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 || fields["username"] != "public" {
		t.Fatalf("unexpected public fields: %v", fields)
	}
}

func TestLoginPersistenceFailureReturnsNoCredentials(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	service := NewAccountService(NewAccountRepository(db), nil)
	a := &Account{Username: "failed-login", Password: "test-password"}
	if err := service.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("ALTER TABLE accounts DROP COLUMN refresh_token_expires_at").Error; err != nil {
		t.Fatal(err)
	}
	access, refresh, err := service.Login(ctx, a.Username, "test-password")
	if err == nil || access != "" || refresh != "" {
		t.Fatal("login returned credentials after failed DB update")
	}
}

func TestChangePasswordClearsRefreshLifetime(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	service := NewAccountService(NewAccountRepository(db), nil)
	a := &Account{Username: "password", Password: "old-password"}
	if err := service.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	_, refresh, err := service.Login(ctx, a.Username, "old-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ChangePassword(ctx, a.Username, "old-password", "new-password"); err != nil {
		t.Fatal(err)
	}
	stored, err := service.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.RefreshTokenExpiresAt != nil || stored.RefreshToken != "" || stored.Token != "" {
		t.Fatal("password change did not clear session")
	}
	if _, _, _, err := service.RefreshAccessToken(ctx, refresh); !errors.Is(err, ErrInvalidRefreshToken) {
		t.Fatalf("old refresh after password change: %v", err)
	}
}

func TestMigrationDoesNotGrantLegacyExpiry(t *testing.T) {
	db := openTestAccountDB(t)
	if err := db.Exec("ALTER TABLE accounts DROP COLUMN refresh_token_expires_at").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO accounts (username, token, refresh_token) VALUES (?, ?, ?)", "pre-migration", "old-access", "old-refresh").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&Account{}); err != nil {
		t.Fatal(err)
	}
	service := NewAccountService(NewAccountRepository(db), nil)
	a, err := service.FindByUsername(context.Background(), "pre-migration")
	if err != nil {
		t.Fatal(err)
	}
	if a.RefreshTokenExpiresAt != nil {
		t.Fatal("migration granted legacy credential a deadline")
	}
	if _, _, _, err := service.RefreshAccessToken(context.Background(), "old-refresh"); !errors.Is(err, ErrInvalidRefreshToken) {
		t.Fatalf("migrated legacy credential accepted: %v", err)
	}
}

func TestSlidingRefreshHasNoAbsoluteLifetimeCap(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	service := NewAccountService(NewAccountRepository(db), nil)
	loginAt := time.Now().UTC().Truncate(time.Millisecond)
	now := loginAt
	service.now = func() time.Time { return now }
	service.accountRepository.now = service.now
	deadline := loginAt.Add(7 * 24 * time.Hour)
	a := &Account{Username: "sliding", Token: "original", RefreshToken: "same-refresh", RefreshTokenExpiresAt: &deadline}
	if err := db.Create(a).Error; err != nil {
		t.Fatal(err)
	}
	// 第 6、12、18 天刷新，每次都只续到本次刷新起七天，可越过最初第七天。
	for _, day := range []int{6, 12, 18} {
		now = loginAt.Add(time.Duration(day) * 24 * time.Hour)
		if _, _, _, err := service.RefreshAccessToken(ctx, a.RefreshToken); err != nil {
			t.Fatalf("day %d: %v", day, err)
		}
		stored, err := service.FindByID(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !stored.RefreshTokenExpiresAt.Equal(now.Add(7*24*time.Hour)) || stored.RefreshToken != a.RefreshToken {
			t.Fatal("sliding lifetime or credential changed unexpectedly")
		}
	}
	now = loginAt.Add(25 * 24 * time.Hour)
	if _, _, _, err := service.RefreshAccessToken(ctx, a.RefreshToken); !errors.Is(err, ErrInvalidRefreshToken) {
		t.Fatalf("expired sliding credential accepted: %v", err)
	}
	stored, err := service.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.RefreshTokenExpiresAt.Equal(now) {
		t.Fatal("failed refresh extended expiry")
	}
}

func TestRefreshWriteFailureDoesNotRenewSession(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	service := NewAccountService(NewAccountRepository(db), nil)
	deadline := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	a := &Account{Username: "write-failure", Token: "original", RefreshToken: "refresh", RefreshTokenExpiresAt: &deadline}
	if err := db.Create(a).Error; err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected update failure")
	if err := db.Callback().Update().Before("gorm:update").Register("test:fail_session_update", func(tx *gorm.DB) { tx.AddError(injected) }); err != nil {
		t.Fatal(err)
	}
	if token, _, _, err := service.RefreshAccessToken(ctx, a.RefreshToken); !errors.Is(err, injected) || token != "" {
		t.Fatalf("failed write returned credentials: %v", err)
	}
	stored, err := service.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Token != a.Token || !stored.RefreshTokenExpiresAt.Equal(deadline) {
		t.Fatal("failed refresh changed persisted session")
	}
}

func TestConcurrentRefreshSerializesRenewal(t *testing.T) {
	db := openTestAccountDB(t)
	ctx := context.Background()
	repo := NewAccountRepository(db)
	now := time.Now().UTC().Truncate(time.Millisecond)
	deadline := now.Add(time.Hour)
	a := &Account{Username: "concurrent", Token: "original", RefreshToken: "refresh", RefreshTokenExpiresAt: &deadline}
	if err := db.Create(a).Error; err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	repo.now = func() time.Time { return now.Add(time.Duration(calls.Add(1)) * time.Hour) }
	// 首次锁内校验在 now+1h，需仍严格早于旧期限。
	deadline = now.Add(2 * time.Hour)
	if err := db.Model(a).Update("refresh_token_expires_at", deadline).Error; err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 3)
	for i := range 3 {
		go func(i int) {
			<-start
			_, err := repo.RefreshToken(ctx, a.ID, a.RefreshToken, fmt.Sprintf("access-%d", i))
			results <- err
		}(i)
	}
	close(start)
	for range 3 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	stored, err := repo.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.RefreshTokenExpiresAt.Equal(now.Add(3*time.Hour + 7*24*time.Hour)) {
		t.Fatal("concurrent refresh lost latest renewal")
	}
}
