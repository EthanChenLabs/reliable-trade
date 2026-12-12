package user

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

var (
	errCredentials  = httpserver.NewError(http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid credentials")
	errRegistration = httpserver.NewError(http.StatusConflict, "REGISTRATION_UNAVAILABLE", "registration unavailable")
	// 未找到用户时也执行一次相同成本的校验，避免快速返回暴露账户是否存在。
	dummyHash = sync.OnceValues(func() ([]byte, error) {
		return bcrypt.GenerateFromPassword(nil, bcrypt.DefaultCost)
	})
)

type credentials struct {
	TenantCode string `json:"tenant_code"`
	Email      string `json:"email"`
	Password   string `json:"password"`
}

func readCredentials(c *gin.Context) (credentials, bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var in credentials
	if c.ShouldBindJSON(&in) != nil {
		return credentials{}, false
	}
	in.TenantCode = strings.TrimSpace(in.TenantCode)
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	addr, err := mail.ParseAddress(in.Email)
	return in, err == nil && addr.Address == in.Email && len(in.Email) <= 255 &&
		len(in.TenantCode) > 0 && len(in.TenantCode) <= 64 && len(in.Password) >= 8 && len(in.Password) <= 72
}

type account struct {
	ID           uint64
	TenantID     uint64
	Email        string
	PasswordHash string
}

func (account) TableName() string { return "users" }

// activeTenant 只解析已有的、启用的租户编码。身份入口不接受客户端传入的数字 ID。
func activeTenant(db *gorm.DB, code string) (uint64, error) {
	var t struct{ ID uint64 }
	err := db.Table("tenants").Select("id").Where("code = ? AND status = 'ACTIVE'", code).Take(&t).Error
	return t.ID, err
}

func register(ctx context.Context, db *gorm.DB, in credentials) (uint64, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		return 0, err
	}
	var u account
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		tid, err := activeTenant(tx.Clauses(clause.Locking{Strength: "SHARE"}), in.TenantCode)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errRegistration
		}
		if err != nil {
			return err
		}
		// 除租户和凭据外只用数据库默认值，用户角色固定为 CUSTOMER。
		u = account{TenantID: tid, Email: in.Email, PasswordHash: string(hash)}
		if err := tx.Create(&u).Error; err != nil {
			if database.IsDuplicateKey(err) {
				return errRegistration
			}
			return err
		}
		return nil
	})
	return u.ID, err
}

func authenticate(ctx context.Context, db *gorm.DB, in credentials) (account, error) {
	db = db.WithContext(ctx)
	tid, err := activeTenant(db, in.TenantCode)
	var u account
	if err == nil {
		tctx := tenant.WithID(ctx, tenant.ID(tid))
		err = db.Scopes(tenant.Scope(tctx)).Where("email = ? AND status = 'ACTIVE'", in.Email).Take(&u).Error
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return account{}, err
	}
	hash := []byte(u.PasswordHash)
	// devtool seed 创建的演示用户没有可用密码。
	_, hashErr := bcrypt.Cost(hash)
	if hashErr != nil {
		hash, err = dummyHash()
		if err != nil {
			return account{}, err
		}
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(in.Password)) != nil || hashErr != nil {
		return account{}, errCredentials
	}
	return u, nil
}
