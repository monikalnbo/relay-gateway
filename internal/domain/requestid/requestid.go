package requestid

import "regexp"

// 格式：4 组 4 位小写十六进制，连字符分隔。生成用密码学随机数（infrastructure 注入），
// 数据库唯一约束兜底，撞了重新生成。
var pattern = regexp.MustCompile(`^[0-9a-f]{4}(-[0-9a-f]{4}){3}$`)

type ID string

func (id ID) Valid() bool { return pattern.MatchString(string(id)) }
