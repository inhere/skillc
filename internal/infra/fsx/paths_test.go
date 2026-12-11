package fsx

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExpandPath_HomeDir(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	got, err := ExpandPath("~/skillc-test", filepath.Join(home, "project"))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "skillc-test")
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestExpandPath_EnvVar(t *testing.T) {
	if err := os.Setenv("SKILLC_TMP", "env-dir"); err != nil {
		t.Fatal(err)
	}
	defer os.Unsetenv("SKILLC_TMP")

	got, err := ExpandPath("$SKILLC_TMP/config.yaml", "/tmp/base")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, filepath.Join("env-dir", "config.yaml")) {
		t.Fatalf("expected expanded env path, got %q", got)
	}
}

func TestExpandPath_RelativeToBaseDir(t *testing.T) {
	base := filepath.Join(string(filepath.Separator), "workspace", "skillc")
	got, err := ExpandPath("./configs/app.yaml", base)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(base, "configs", "app.yaml")
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// SafeJoin 是第三方内容（SKILL.md、registry 目录、归档条目）进入文件系统的唯一入口。
func TestSafeJoin(t *testing.T) {
	base := filepath.Join(t.TempDir(), "skills")

	cases := []struct {
		name    string
		rel     string
		wantRel string
		wantErr bool
		goos    string
	}{
		{name: "segment", rel: "hello-skill", wantRel: "hello-skill"},
		{name: "nested", rel: "nested/dir/file.md", wantRel: filepath.Join("nested", "dir", "file.md")},
		{name: "backslash", rel: `nested\file.md`, wantRel: filepath.Join("nested", "file.md")},
		{name: "leading slash stays local", rel: "/skill/file.md", wantRel: filepath.Join("skill", "file.md")},
		{name: "dot", rel: ".", wantRel: ""},
		{name: "parent escape", rel: "../outside", wantErr: true},
		{name: "nested escape", rel: "a/../../outside", wantErr: true},
		// 反斜杠在非 Windows 上只是普通字符，但归一化后仍然是 ".." 段
		{name: "backslash escape", rel: `..\outside`, wantErr: true},
		// 盘符只在 Windows 上才是绝对路径，Linux 下就是一个带冒号的文件名
		{name: "windows volume", rel: `C:\Windows\system32`, wantErr: true, goos: "windows"},
		{name: "empty", rel: "   ", wantErr: true},
	}

	for _, tt := range cases {
		if tt.goos != "" && runtime.GOOS != tt.goos {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			got, err := SafeJoin(base, tt.rel)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("SafeJoin(%q) = %q, want an error", tt.rel, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SafeJoin(%q) unexpected error: %v", tt.rel, err)
			}
			baseAbs, err := filepath.Abs(base)
			if err != nil {
				t.Fatal(err)
			}
			want := baseAbs
			if tt.wantRel != "" {
				want = filepath.Join(baseAbs, tt.wantRel)
			}
			if got != want {
				t.Fatalf("SafeJoin(%q) = %q want %q", tt.rel, got, want)
			}
		})
	}
}

func TestValidateRelPath(t *testing.T) {
	for _, ok := range []string{"skill", "a/b.md", "a\\b.md", "/a/b.md", "./a"} {
		if err := ValidateRelPath(ok); err != nil {
			t.Fatalf("ValidateRelPath(%q) unexpected error: %v", ok, err)
		}
	}
	bad := []string{"", "  ", "..", "../x", "a/../../b", `..\x`}
	if runtime.GOOS == "windows" {
		// 盘符写法只在 Windows 上被当成绝对路径
		bad = append(bad, `C:\x`)
	}
	for _, bad := range bad {
		if err := ValidateRelPath(bad); err == nil {
			t.Fatalf("ValidateRelPath(%q) = nil, want an error", bad)
		}
	}
}
