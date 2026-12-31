package requestid

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"regexp"
)

// 格式：4 组 4 位小写十六进制，连字符分隔。生成用密码学随机数，
// 数据库唯一约束兜底，撞了重新生成。
var pattern = regexp.MustCompile(`^[0-9a-f]{4}(-[0-9a-f]{4}){3}$`)

type ID string

func (id ID) Valid() bool    { return pattern.MatchString(string(id)) }
func (id ID) String() string { return string(id) }

// Generate 使用 crypto/rand 生成符合契约格式的请求 ID。
func Generate() (ID, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return ID(fmt.Sprintf("%04x-%04x-%04x-%04x",
		binary.BigEndian.Uint16(b[0:2]),
		binary.BigEndian.Uint16(b[2:4]),
		binary.BigEndian.Uint16(b[4:6]),
		binary.BigEndian.Uint16(b[6:8]),
	)), nil
}
