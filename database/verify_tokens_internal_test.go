package database

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type tokenSQLCounter struct{ n int }

func (l *tokenSQLCounter) LogMode(gormlogger.LogLevel) gormlogger.Interface { return l }
func (l *tokenSQLCounter) Info(context.Context, string, ...interface{})     {}
func (l *tokenSQLCounter) Warn(context.Context, string, ...interface{})     {}
func (l *tokenSQLCounter) Error(context.Context, string, ...interface{})    {}
func (l *tokenSQLCounter) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	if sql != "" {
		l.n++
	}
}

func encryptForVerifyTest(secret, token string) (string, error) {
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, nonce, []byte(token), nil)
	return base64.RawURLEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func openTokenTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.SubscriptionGroup{}, &model.SubscriptionMember{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestVerifySubscriptionTokensBatchGrowthAndDecryptErrors(t *testing.T) {
	// Build paired DBs with 1000 rows first, then 10000 rows to compare SQL
	// growth (bounded chunks instead of one SELECT per member).
	run := func(n int) int {
		src := openTokenTestDB(t)
		dst := openTokenTestDB(t)
		const secret = "verify-secret"
		groups := make([]model.SubscriptionGroup, 0, n/2+1)
		members := make([]model.SubscriptionMember, 0, n)
		for i := 1; i <= n/2; i++ {
			expected, err := encryptForVerifyTest(secret, "group-token")
			if err != nil {
				t.Fatal(err)
			}
			groups = append(groups, model.SubscriptionGroup{Id: uint(i), SubID: fmt.Sprintf("g%d", i), ShortCode: fmt.Sprintf("s%d", i), TokenEnc: expected})
		}
		for i := 1; i <= n; i++ {
			expected, err := encryptForVerifyTest(secret, "member-token")
			if err != nil {
				t.Fatal(err)
			}
			members = append(members, model.SubscriptionMember{Id: uint(i), GroupId: 1, ClientId: uint(i), SubID: fmt.Sprintf("m%d", i), ShortCode: fmt.Sprintf("c%d", i), TokenEnc: expected})
		}
		if err := src.CreateInBatches(&groups, 500).Error; err != nil {
			t.Fatal(err)
		}
		if err := src.CreateInBatches(&members, 500).Error; err != nil {
			t.Fatal(err)
		}
		if err := dst.CreateInBatches(&groups, 500).Error; err != nil {
			t.Fatal(err)
		}
		if err := dst.CreateInBatches(&members, 500).Error; err != nil {
			t.Fatal(err)
		}
		counter := &tokenSQLCounter{}
		src.Logger = counter
		dst.Logger = counter
		decrypted, err := verifySubscriptionTokens(src, dst, secret)
		if err != nil {
			t.Fatalf("verifySubscriptionTokens n=%d: %v", n, err)
		}
		if decrypted != n+n/2 {
			t.Fatalf("decrypted = %d, want %d", decrypted, n+n/2)
		}
		return counter.n
	}
	q1k := run(1000)
	q10k := run(10000)
	if q1k > 30 || q10k > 150 {
		t.Fatalf("unbounded token verification queries: 1k=%d 10k=%d", q1k, q10k)
	}
	if q10k < q1k || q10k > q1k*12 {
		t.Fatalf("unexpected token verification SQL growth: 1k=%d 10k=%d", q1k, q10k)
	}

	// Corrupt one target ciphertext non-empty: must fail explicitly.
	src := openTokenTestDB(t)
	dst := openTokenTestDB(t)
	const secret = "verify-secret"
	tok, err := encryptForVerifyTest(secret, "member-token")
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Create(&model.SubscriptionMember{Id: 1, GroupId: 1, ClientId: 1, SubID: "m", ShortCode: "m", TokenEnc: tok}).Error; err != nil {
		t.Fatal(err)
	}
	if err := dst.Create(&model.SubscriptionMember{Id: 1, GroupId: 1, ClientId: 1, SubID: "m", ShortCode: "m", TokenEnc: "not-valid-ciphertext"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := verifySubscriptionTokens(src, dst, secret); err == nil {
		t.Fatal("corrupted target token ciphertext accepted")
	}
	// Non-empty invalid ciphertext on both sides must still be an error, not a
	// silent pass just because both decryptions failed.
	_ = src.Model(&model.SubscriptionMember{}).Where("id = ?", 1).Update("token_enc", "not-valid-ciphertext").Error
	_ = dst.Model(&model.SubscriptionMember{}).Where("id = ?", 1).Update("token_enc", "not-valid-ciphertext").Error
	if _, err := verifySubscriptionTokens(src, dst, secret); err == nil {
		t.Fatal("invalid non-empty ciphertext on both sides accepted")
	}
}
