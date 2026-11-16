package account

import (
	"context"
	"errors"
	"feedsystem_video_go/internal/auth"
	"log"
	"strconv"
	"strings"
	"time"

	rediscache "feedsystem_video_go/internal/middleware/redis"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

const refreshTokenLifetime = 7 * 24 * time.Hour

type AccountService struct {
	accountRepository *AccountRepository
	cache             *rediscache.Client
	now               func() time.Time
}

var (
	ErrInvalidRefreshToken = errors.New("invalid or expired refresh token")
	ErrUsernameTaken       = errors.New("username already exists")
	ErrNewUsernameRequired = errors.New("new_username is required")
)

func NewAccountService(accountRepository *AccountRepository, cache *rediscache.Client) *AccountService {
	return &AccountService{accountRepository: accountRepository, cache: cache, now: time.Now}
}

// CreateAccount 注册账户：先将明文密码转为 bcrypt 哈希，再保存账户。
func (as *AccountService) CreateAccount(ctx context.Context, account *Account) error {
	// 数据库只保存不可逆的密码哈希；登录时校验哈希，不解密密码。
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(account.Password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	account.Password = string(passwordHash)
	if err := as.accountRepository.CreateAccount(ctx, account); err != nil {
		return err
	}
	return nil
}

// Rename 修改用户名并返回携带新用户名的访问令牌。
func (as *AccountService) Rename(ctx context.Context, accountID uint, newUsername string) (string, error) {
	if newUsername == "" {
		return "", ErrNewUsernameRequired
	}

	// JWT 中包含用户名，因此改名时必须重新签发访问令牌。
	token, err := auth.GenerateToken(accountID, newUsername)
	if err != nil {
		return "", err
	}

	// 仓储在同一事务中更新用户名和令牌；唯一键冲突转成“用户名已占用”。
	if err := as.accountRepository.RenameWithToken(ctx, accountID, newUsername, token); err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return "", ErrUsernameTaken
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", err
		}
		return "", err
	}
	// 数据库成功后尽力刷新会话缓存；缓存失败只记录日志，不回滚改名。
	if as.cache != nil {
		cacheCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		if err := as.cache.SetBytes(cacheCtx, as.cache.Key("account:%d", accountID), []byte(token), 24*time.Hour); err != nil {
			log.Printf("failed to set cache: %v", err)
		}
	}
	return token, nil
}

// ChangePassword 验证旧密码、保存新密码哈希，然后退出该账户的当前会话。
func (as *AccountService) ChangePassword(ctx context.Context, username, oldPassword, newPassword string) error {
	account, err := as.FindByUsername(ctx, username)
	if err != nil {
		return err
	}
	// 先证明调用方知道旧密码，才能覆盖密码哈希。
	if err := bcrypt.CompareHashAndPassword([]byte(account.Password), []byte(oldPassword)); err != nil {
		return err
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := as.accountRepository.ChangePassword(ctx, account.ID, string(passwordHash)); err != nil {
		return err
	}
	// 密码更新后清理访问/刷新令牌，避免旧登录会话继续使用。
	if err := as.Logout(ctx, account.ID); err != nil {
		return err
	}
	return nil
}

// FindByID 按账户 ID 查询完整账户；密码和令牌依靠模型的 json:"-" 避免输出。
func (as *AccountService) FindByID(ctx context.Context, id uint) (*Account, error) {
	if account, err := as.accountRepository.FindByID(ctx, id); err != nil {
		return nil, err
	} else {
		return account, nil
	}
}

// FindByUsername 按用户名查询完整账户，也供登录和改密流程使用。
func (as *AccountService) FindByUsername(ctx context.Context, username string) (*Account, error) {
	if account, err := as.accountRepository.FindByUsername(ctx, username); err != nil {
		return nil, err
	} else {
		return account, nil
	}
}

// Login 校验密码并签发访问/刷新令牌；返回值依次为两种令牌和错误。
func (as *AccountService) Login(ctx context.Context, username, password string) (string, string, error) {
	account, err := as.FindByUsername(ctx, username)
	if err != nil {
		return "", "", err
	}
	// 使用 bcrypt 对比明文输入与已保存哈希，不直接比较字符串。
	if err := bcrypt.CompareHashAndPassword([]byte(account.Password), []byte(password)); err != nil {
		return "", "", err
	}
	accessToken, err := auth.GenerateToken(account.ID, account.Username)
	if err != nil {
		return "", "", err
	}
	refreshToken, err := auth.GenerateRefreshToken(account.ID)
	if err != nil {
		return "", "", err
	}
	// 先持久化本次令牌，作为该账户当前会话的有效凭据。
	expiresAt := as.now().Add(refreshTokenLifetime).Truncate(time.Millisecond)
	if err := as.accountRepository.Login(ctx, account.ID, accessToken, refreshToken, expiresAt); err != nil {
		return "", "", err
	}
	as.cacheSession(ctx, account.ID, accessToken, refreshToken, expiresAt)
	return accessToken, refreshToken, nil
}

// cacheSession 在数据库提交后尽力写入双令牌缓存；刷新映射的 TTL 取持久化期限的剩余时间。
func (as *AccountService) cacheSession(ctx context.Context, accountID uint, accessToken, refreshToken string, expiresAt time.Time) {
	if as.cache == nil {
		return
	}
	cacheCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := as.cache.SetBytes(cacheCtx, as.cache.Key("account:%d", accountID), []byte(accessToken), 24*time.Hour); err != nil {
		log.Printf("failed to set cache: %v", err)
	}
	ttl := expiresAt.Sub(as.now())
	if ttl <= 0 {
		return
	}
	if err := as.cache.SetBytes(cacheCtx, as.cache.Key("account:%d:refresh", accountID), []byte(refreshToken), ttl); err != nil {
		log.Printf("failed to set refresh cache: %v", err)
	}
	ttl = expiresAt.Sub(as.now())
	if ttl <= 0 {
		return
	}
	if err := as.cache.SetBytes(cacheCtx, as.cache.Key("refresh:%s", refreshToken), []byte(strconv.FormatUint(uint64(accountID), 10)), ttl); err != nil {
		log.Printf("failed to set refresh lookup: %v", err)
	}
}

// Logout 清理账户当前访问令牌、刷新令牌及相应缓存。
func (as *AccountService) Logout(ctx context.Context, accountID uint) error {
	account, err := as.FindByID(ctx, accountID)
	if err != nil {
		return err
	}
	// 删除两类会话缓存和刷新令牌反查项，最后由仓储清空数据库令牌。
	if as.cache != nil {
		cacheCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		if err := as.cache.Del(cacheCtx, as.cache.Key("account:%d", account.ID)); err != nil {
			log.Printf("failed to del cache: %v", err)
		}
		if err := as.cache.Del(cacheCtx, as.cache.Key("account:%d:refresh", account.ID)); err != nil {
			log.Printf("failed to del refresh cache: %v", err)
		}
		if account.RefreshToken != "" {
			if err := as.cache.Del(cacheCtx, as.cache.Key("refresh:%s", account.RefreshToken)); err != nil {
				log.Printf("failed to del refresh lookup: %v", err)
			}
		}
	}
	return as.accountRepository.Logout(ctx, account.ID)
}

// UpdateAvatar 更新指定账户的头像地址；上传文件由 handler 负责。
func (as *AccountService) UpdateAvatar(ctx context.Context, accountID uint, avatarURL string) error {
	return as.accountRepository.UpdateAvatar(ctx, accountID, avatarURL)
}

// UpdateProfile 仅更新请求中非空的资料字段，不将未提供字段覆盖为空。
func (as *AccountService) UpdateProfile(ctx context.Context, accountID uint, req *UpdateProfileRequest) error {
	// 先按原始字符串是否非空判断，再去掉两端空白；空字符串跳过，纯空白会被更新为空。
	updates := map[string]interface{}{}
	if req.Bio != "" {
		updates["bio"] = strings.TrimSpace(req.Bio)
	}
	if req.AvatarURL != "" {
		updates["avatar_url"] = strings.TrimSpace(req.AvatarURL)
	}
	if len(updates) == 0 {
		return errors.New("nothing to update")
	}
	return as.accountRepository.UpdateFields(ctx, accountID, updates)
}

// canRefresh 以数据库保存的当前期限为准，等于期限或旧记录为 NULL 均拒绝。
func (a *Account) canRefresh(refreshToken string, now time.Time) bool {
	return refreshToken != "" && a.RefreshToken == refreshToken &&
		a.RefreshTokenExpiresAt != nil && a.RefreshTokenExpiresAt.After(now)
}

// RefreshAccessToken 签发新访问令牌，并将原刷新凭证续期七天，不轮换凭证。
func (as *AccountService) RefreshAccessToken(ctx context.Context, refreshToken string) (string, uint, string, error) {
	if refreshToken == "" {
		return "", 0, "", ErrInvalidRefreshToken
	}
	var account *Account
	// Redis 只加速定位账户；所有路径统一校验持久化凭证和期限。
	if as.cache != nil {
		cacheCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		b, err := as.cache.GetBytes(cacheCtx, as.cache.Key("refresh:%s", refreshToken))
		cancel()
		if err == nil {
			if id, err := strconv.ParseUint(string(b), 10, 64); err == nil {
				cached, err := as.FindByID(ctx, uint(id))
				if err == nil && cached.RefreshToken == refreshToken {
					account = cached
				}
			}
		}
	}
	if account == nil {
		var err error
		account, err = as.accountRepository.FindByRefreshToken(ctx, refreshToken)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				err = ErrInvalidRefreshToken
			}
			return "", 0, "", err
		}
	}
	if !account.canRefresh(refreshToken, as.now()) {
		return "", 0, "", ErrInvalidRefreshToken
	}
	newToken, err := auth.GenerateToken(account.ID, account.Username)
	if err != nil {
		return "", 0, "", err
	}
	// 行锁事务在写入前重新检查凭证和期限，再原子更新访问令牌与刷新期限。
	expiresAt, err := as.accountRepository.RefreshToken(ctx, account.ID, refreshToken, newToken)
	if err != nil {
		return "", 0, "", err
	}
	as.cacheSession(ctx, account.ID, newToken, refreshToken, expiresAt)
	return newToken, account.ID, account.Username, nil
}
