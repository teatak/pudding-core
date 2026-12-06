package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
)

const (
	SessionIDPrefix = "sess"
	idLength        = 12
)

var idEncoding = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

// NewID 生成 prefix_<12位小写Crockford Base32> 形式的实体 ID（如 sess_7k3m9p2q4r8x）。
func NewID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + "_" + idEncoding.EncodeToString(b)[:idLength]
}

// NewSessionID 生成统一格式的会话 ID（sess_<12位Base32>）。
func NewSessionID() string {
	return NewID(SessionIDPrefix)
}

// RequestSessionID 根据幂等创建键派生稳定的短会话 ID（sess_<12位Base32>）。
func RequestSessionID(requestID string) string {
	sum := sha256.Sum256([]byte("pudding:session-request:" + requestID))
	return SessionIDPrefix + "_" + idEncoding.EncodeToString(sum[:8])[:idLength]
}

// LegacyRequestSessionID 保留升级前 77 字符的幂等会话 ID 派生规则，仅用于 CreateSessionOnce 兼容回查。
func LegacyRequestSessionID(requestID string) string {
	return fmt.Sprintf("sess_request_%x", sha256.Sum256([]byte(requestID)))
}
