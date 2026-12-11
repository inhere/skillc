package fsx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func ExpandPath(path string, baseDir string) (string, error) {
	expanded := os.ExpandEnv(path)
	if strings.HasPrefix(expanded, "~/") || expanded == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if expanded == "~" {
			return filepath.Clean(home), nil
		}
		expanded = filepath.Join(home, expanded[2:])
	}

	if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded), nil
	}

	if baseDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		baseDir = cwd
	}

	return filepath.Clean(filepath.Join(baseDir, expanded)), nil
}

// SafeJoin 把一个可能来自第三方内容（SKILL.md 的前 matter、registry 目录、
// 归档条目）或用户输入的相对路径拼到底层目录 baseDir 之下，保证结果不会逃出 baseDir。
//
// 净化用 Go 生态里公认的写法 filepath.Clean("/" + p)：前缀一个斜杠之后，任何 ".."
// 都只会在根下被解析掉，结果必定以 "/" 开头，因此不可能逃出根；再去掉前导斜杠，
// 交给 filepath.Join 拼到 baseDir 之下。这同时也是 CodeQL go/path-injection 认可的
// sanitizer 写法（见 inhere-tools/codeql/README.md），自写的 Rel/HasPrefix 校验不算。
//
// 另外做两件显式校验，纵深防御并让行为可预期而不是静默改写：
//   - 拒绝绝对路径与盘符（C:\x、\\server\share）
//   - 拒绝含 ".." 路径段的输入
//
// relPath 为 "." 时返回 baseDir 本身。返回值可直接用于 os.* 调用。
func SafeJoin(baseDir, relPath string) (string, error) {
	if err := ValidateRelPath(relPath); err != nil {
		return "", err
	}

	// 统一分隔符后去掉前导斜杠：反斜杠在 Windows 下同样是分隔符；
	// 调用方给的常常是「相对某个根」的写法，前导斜杠不代表文件系统绝对路径。
	raw := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/"), "/")

	// 关键一步：Clean("/" + p) 保证结果以 "/" 开头，任何 ".." 都逃不出根
	rel := strings.TrimPrefix(filepath.Clean("/"+raw), "/")
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	if rel == "" || rel == "." {
		return baseAbs, nil
	}

	target := filepath.Join(baseAbs, filepath.FromSlash(rel))

	// 纵深防御：再确认结果确实落在 baseDir 之内
	back, err := filepath.Rel(baseAbs, target)
	if err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("fsx: path escapes base dir: %q", relPath)
	}
	return target, nil
}

// ValidateRelPath 校验 p 是一个可以安全拼接的相对路径：非空、不是绝对路径、
// 不带盘符、不含 ".." 段。
func ValidateRelPath(p string) error {
	raw := strings.Trim(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "/")
	if raw == "" {
		return fmt.Errorf("fsx: empty path")
	}
	if filepath.IsAbs(raw) || filepath.VolumeName(raw) != "" {
		return fmt.Errorf("fsx: absolute path not allowed: %q", p)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return fmt.Errorf("fsx: path must not contain '..': %q", p)
		}
	}
	return nil
}
