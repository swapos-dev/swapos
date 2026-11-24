package policy

import "testing"

func TestPathGlob(t *testing.T) {
	cases := []struct {
		pat, in string
		want    bool
	}{
		{"/etc/**", "/etc/passwd", true},
		{"/etc/**", "/etc/ssh/sshd_config", true},
		{"/etc/**", "/etc", true},
		{"/etc/**", "/etcetera/x", false},
		{"/etc/**", "/usr/etc/x", false},
		{"**/.env*", "/home/u/proj/.env", true},
		{"**/.env*", "/home/u/proj/.env.local", true},
		{"**/.env*", ".env", true},
		{"**/.env*", "/home/u/proj/env", false},
		{"**/.env*", "/home/u/.envdir/file", false}, // * does not cross "/"
		{"**/*.pem", "/a/b/c/key.pem", true},
		{"**/*.pem", "key.pem", true},
		{"**/*.pem", "/a/key.pem.txt", false},
		{"**/id_rsa*", "/root/.ssh/id_rsa", true},
		{"**/id_rsa*", "/root/.ssh/id_rsa.pub", true},
		{"/a/*/c", "/a/b/c", true},
		{"/a/*/c", "/a/b/x/c", false},
		{"/a/**/c", "/a/c", true},
		{"/a/**/c", "/a/b/x/c", true},
		{"/a/?", "/a/b", true},
		{"/a/?", "/a/bc", false},
		{"/a/?", "/a//", false},
		{"/a.b", "/axb", false}, // "." is literal
		{"src/**/*.go", "src/x/y/z.go", true},
		{"src/**/*.go", "src/z.go", true},
		{"a**b", "a/x/b", true}, // bare ** crosses "/"
	}
	for _, c := range cases {
		re, err := compileGlob(c.pat, true)
		if err != nil {
			t.Fatalf("%q: %v", c.pat, err)
		}
		if got := re.MatchString(c.in); got != c.want {
			t.Errorf("path glob %q vs %q = %v, want %v", c.pat, c.in, got, c.want)
		}
	}
}

func TestPlainGlob(t *testing.T) {
	cases := []struct {
		pat, in string
		want    bool
	}{
		{"*", "anything at all", true},
		{"Bash", "Bash", true},
		{"Bash", "bash", false},
		{"mcp__*", "mcp__srv__tool", true},
		{"mcp__srv__*", "mcp__other__tool", false},
		{"git push * --force*", "git push origin --force", true},
		{"git push * --force*", "git push --force origin", false},
		{"http://*", "http://x/y z", true},
		{"a?c", "abc", true},
		{"a?c", "a/c", true},
	}
	for _, c := range cases {
		re, err := compileGlob(c.pat, false)
		if err != nil {
			t.Fatalf("%q: %v", c.pat, err)
		}
		if got := re.MatchString(c.in); got != c.want {
			t.Errorf("glob %q vs %q = %v, want %v", c.pat, c.in, got, c.want)
		}
	}
}
