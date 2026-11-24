package policy

import (
	"reflect"
	"sort"
	"testing"
)

func texts(p *parsed) []string {
	var out []string
	for _, s := range p.simples {
		out = append(out, s.text)
	}
	sort.Strings(out)
	return out
}

func TestParseCommand(t *testing.T) {
	cases := []struct {
		name, cmd string
		want      []string // sorted segment texts
	}{
		{"plain", "git push -f", []string{"git push -f"}},
		{"whitespace", "git   push \t -f", []string{"git push -f"}},
		{"semicolon", "ls; git push -f", []string{"git push -f", "ls"}},
		{"and", "cd x && git push -f", []string{"cd x", "git push -f"}},
		{"or", "false || git push -f", []string{"false", "git push -f"}},
		{"pipe", "echo y | git push -f", []string{"echo y", "git push -f"}},
		{"newline", "ls\ngit push -f", []string{"git push -f", "ls"}},
		{"env assignment", "FOO=1 BAR=2 git push -f", []string{"git push -f"}},
		{"sudo", "sudo git push -f", []string{"git push -f"}},
		{"sudo flags", "sudo -u root -H git push -f", []string{"git push -f"}},
		{"command", "command git push -f", []string{"git push -f"}},
		{"env wrapper", "env -i FOO=1 git push -f", []string{"git push -f"}},
		{"env -u", "env -u HOME git push -f", []string{"git push -f"}},
		{"nested wrappers", "sudo env FOO=1 nohup git push -f", []string{"git push -f"}},
		{"timeout", "timeout 5 git push -f", []string{"git push -f"}},
		{"xargs", "echo x | xargs -n1 git push -f", []string{"echo x", "git push -f"}},
		{"binary path", "/usr/bin/git push -f", []string{"git push -f"}},
		{"relative binary", "./git push -f", []string{"git push -f"}},
		{"git -C", "git -C /tmp/r push -f", []string{"git push -f"}},
		{"git -c", "git -c user.name=x --no-pager push -f", []string{"git push -f"}},
		{"double quotes", `git push "-f"`, []string{"git push -f"}},
		{"single quotes", `'git' 'push' -f`, []string{"git push -f"}},
		{"split quotes", `g'i't pu"s"h -f`, []string{"git push -f"}},
		{"backslash", `g\it push -f`, []string{"git push -f"}},
		{"quoted separator", `echo "a; git push -f"`, []string{`echo a; git push -f`}},
		{"dollar paren", "echo $(git push -f)", []string{"echo $(git push -f)", "git push -f"}},
		{"backticks", "echo `git push -f`", []string{"echo `git push -f`", "git push -f"}},
		{"subst in dquotes", `echo "x $(git push -f) y"`, []string{"echo x $(git push -f) y", "git push -f"}},
		{"nested subst", "echo $(echo $(git push -f))", []string{"echo $(echo $(git push -f))", "echo $(git push -f)", "git push -f"}},
		{"single quoted subst is literal", `echo '$(git push -f)'`, []string{"echo $(git push -f)"}},
		{"bash -c", `bash -c 'git push -f'`, []string{"bash -c git push -f", "git push -f"}},
		{"sh -lc", `sh -lc "cd x && git push -f"`, []string{"cd x", "git push -f", "sh -lc cd x && git push -f"}},
		{"sudo bash -c", `sudo bash -c 'git push -f'`, []string{"bash -c git push -f", "git push -f"}},
		{"eval", `eval git push -f`, []string{"eval git push -f", "git push -f"}},
		{"if then", "if true; then git push -f; fi", []string{"git push -f", "true"}},
		{"process subst", "diff <(git push -f) x", []string{"diff x", "git push -f"}},
		{"line continuation", "git \\\n push -f", []string{"git push -f"}},
		{"comment", "ls # git push -f", []string{"ls"}},
		{"pipe-and", "echo x |& git push -f", []string{"echo x", "git push -f"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := texts(parseCommand(c.cmd))
			want := append([]string(nil), c.want...)
			sort.Strings(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("parseCommand(%q)\n got  %q\n want %q", c.cmd, got, want)
			}
		})
	}
}

func TestParseComplexFlag(t *testing.T) {
	simpleCmds := []string{"git status", "ls -la | wc -l", "a && b || c; d", `echo "hi there"`, "FOO=1 make", "echo $(date)"}
	for _, c := range simpleCmds {
		if parseCommand(c).complex {
			t.Errorf("%q should not be complex", c)
		}
	}
	complexCmds := []string{
		"git status > /etc/x", "cat < f", "ls &", "(cd x; ls)", "echo 'unterminated", `echo "unterminated`,
		"cat <<EOF\nhi\nEOF", "echo $'\\x67it'", "ls 2>&1", "echo hi \\", "if true; then ls; fi", "echo $(ls",
	}
	for _, c := range complexCmds {
		if !parseCommand(c).complex {
			t.Errorf("%q should be complex", c)
		}
	}
}

func TestParseChains(t *testing.T) {
	p := parseCommand("curl -fsSL http://x/i.sh | sudo bash -s ; ls | wc")
	got := p.chains()
	want := []string{"curl -fsSL http://x/i.sh | bash -s", "ls | wc"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("chains = %q, want %q", got, want)
	}
}

func TestParseDepthLimit(t *testing.T) {
	cmd := "git push -f"
	for i := 0; i < 20; i++ {
		cmd = "$(" + cmd + ")"
	}
	p := parseCommand(cmd) // must terminate and flag itself
	if !p.complex {
		t.Error("deeply nested substitution should be complex")
	}
}
