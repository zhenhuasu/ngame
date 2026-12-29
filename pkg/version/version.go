// Package version 提供客户端版本号的宽松解析与比较。
//
// 版本号采用点分数字（1~3 段，例如 "1"、"1.2"、"1.2.3"），用于配置发布校验与网关强更判定；
// 解析非法时按 0.0.0 处理，保证非法客户端版本头被视为最低版本而不是绕过强更。
package version

import (
	"strconv"
	"strings"
)

// Normalize 清理版本号首尾空白与常见前缀 v。
func Normalize(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > 0 && (s[0] == 'v' || s[0] == 'V') {
		s = s[1:]
	}
	return s
}

// Parse 解析点分数字版本，返回补齐到三段后的值；非法返回零值与 false。
func Parse(raw string) ([3]int, bool) {
	s := Normalize(raw)
	if s == "" {
		return [3]int{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, part := range parts {
		if part == "" {
			return [3]int{}, false
		}
		for j := 0; j < len(part); j++ {
			if part[j] < '0' || part[j] > '9' {
				return [3]int{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// Valid 判断版本号是否合法。
func Valid(raw string) bool {
	_, ok := Parse(raw)
	return ok
}

// Compare 比较两个版本号，返回 -1 / 0 / 1。
//
// 非法版本按 0.0.0 参与比较，因此非法客户端版本会被判定为低于任何有效最低版本。
func Compare(a, b string) int {
	av, _ := Parse(a)
	bv, _ := Parse(b)
	for i := 0; i < 3; i++ {
		if av[i] < bv[i] {
			return -1
		}
		if av[i] > bv[i] {
			return 1
		}
	}
	return 0
}
