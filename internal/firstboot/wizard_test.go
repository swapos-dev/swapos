//go:build linux

package firstboot

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// session runs "swapos init" as root with the given input.
func session(t *testing.T, s *system, input string) (code int, out string) {
	t.Helper()
	var buf bytes.Buffer
	// One byte at a time, as from a slow pipe or a console.
	code = s.main(0, nil, &oneByte{strings.NewReader(input)}, &buf, &buf)
	return code, buf.String()
}

type oneByte struct{ r io.Reader }

func (o *oneByte) Read(p []byte) (int, error) { return o.r.Read(p[:min(len(p), 1)]) }

func TestMainRefusesNonRoot(t *testing.T) {
	for _, args := range [][]string{nil, {"apply"}} {
		var errOut bytes.Buffer
		s := testSystem(t) // run fails the test on any command
		if code := s.main(1000, args, strings.NewReader(""), io.Discard, &errOut); code != 1 {
			t.Errorf("%v: status %d", args, code)
		}
		if !strings.Contains(errOut.String(), "root") {
			t.Errorf("%v: %q", args, errOut.String())
		}
	}
}

func TestMainUsage(t *testing.T) {
	for _, args := range [][]string{{"--force"}, {"apply", "x"}, {"format"}} {
		s := testSystem(t)
		if code := s.main(0, args, strings.NewReader(""), io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: status %d", args, code)
		}
	}
}

// fullWorld has a blank disk and no data volume yet; after formatting, the
// account tools work as in applyWorld.
func fullWorld(t *testing.T) (*diskWorld, *applyWorld) {
	t.Helper()
	d := newDiskWorld(t)
	a := newApplyWorld(t)
	// Use the disk world's tree with the account files and fakes of the other.
	diskRun := d.s.run
	accountRun := a.s.run
	a.s.sysBlock, a.s.sysDevBlock, a.s.devDir = d.s.sysBlock, d.s.sysDevBlock, d.s.devDir
	a.s.mountinfo, a.s.swaps, a.s.openDisk = d.s.mountinfo, d.s.swaps, d.s.openDisk
	d.s.dataDir = a.s.dataDir
	a.s.run = func(ctx context.Context, stdin []byte, argv ...string) ([]byte, int, error) {
		switch argv[0] {
		case toolBlkid, toolMkfs, toolMount:
			return diskRun(ctx, stdin, argv...)
		}
		return accountRun(ctx, stdin, argv...)
	}
	return d, a
}

func TestWizardFromBlankDisk(t *testing.T) {
	d, a := fullWorld(t)
	key := newKey(t) + " me@laptop"
	input := a.s.devDir + "/vdb\nadmin\n" + key + "\r\n\n"
	code, out := session(t, a.s, input)
	if code != 0 {
		t.Fatalf("status %d:\n%s", code, out)
	}
	for _, want := range []string{"blank disk:  " + a.s.devDir + "/vdb, 2.0 GiB",
		"not offered: " + a.s.devDir + "/vda", "Reboot now", `The admin "admin" is set up`} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if d.ran(toolMkfs) != 1 {
		t.Errorf("mkfs ran %d times", d.ran(toolMkfs))
	}
	c, err := a.s.loadAdminConfig()
	if err != nil || c.Username != "admin" || !slices.Equal(c.SSHKeys, []string{key}) {
		t.Fatalf("saved %+v, %v", c, err)
	}

	// Running again changes nothing: the empty answer keeps the admin.
	before := read(t, a.s.adminPath())
	code, out = session(t, a.s, "\n")
	if code != 0 || d.ran(toolMkfs) != 1 || read(t, a.s.adminPath()) != before {
		t.Fatalf("second run: status %d:\n%s", code, out)
	}
	for _, want := range []string{"Already mounted", `Configured: admin "admin" with 1 key(s)`, "Kept."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Reboot now") {
		t.Error("asked for a reboot")
	}
	// And with no input at all.
	if code, out = session(t, a.s, ""); code != 0 || read(t, a.s.adminPath()) != before {
		t.Fatalf("run without input: status %d:\n%s", code, out)
	}
}

func TestWizardNeedsTheTypedPathToFormat(t *testing.T) {
	for name, c := range map[string]struct {
		input string
		code  int
	}{
		"skip":       {"\n", 0},
		"no input":   {"", 0},
		"yes":        {"y\n", 1},
		"short name": {"vdb\n", 1},
		"root disk":  {"{dev}/vda\n", 1},
		"no newline": {"{dev}/vdb", 0},
	} {
		t.Run(name, func(t *testing.T) {
			d, a := fullWorld(t)
			code, out := session(t, a.s, strings.ReplaceAll(c.input, "{dev}", a.s.devDir))
			if code != c.code {
				t.Errorf("status %d, want %d:\n%s", code, c.code, out)
			}
			if d.ran(toolMkfs) != 0 {
				t.Fatal("mkfs ran")
			}
			if strings.Contains(out, "[2/3]") {
				t.Error("went on without a data volume")
			}
			if _, err := os.Stat(a.s.adminPath()); err == nil {
				t.Error("saved without a data volume")
			}
		})
	}
}

func TestWizardDoesNotFormatWhenTheLabelExists(t *testing.T) {
	d, a := fullWorld(t)
	d.labels, d.labelRC = "/dev/vdc\n", 0
	code, out := session(t, a.s, a.s.devDir+"/vdb\n")
	if code != 0 || d.ran(toolMkfs) != 0 || !strings.Contains(out, "already carries the label") ||
		strings.Contains(out, "[2/3]") {
		t.Fatalf("status %d:\n%s", code, out)
	}
}

func TestWizardRefusesATmpfsDataDir(t *testing.T) {
	a := newApplyWorld(t)
	write(t, a.s.mountinfo, rootMount+"30 21 0:30 / "+a.s.dataDir+" rw - tmpfs tmpfs rw\n", 0o644)
	code, out := session(t, a.s, "admin\n"+newKey(t)+"\n\n")
	if code != 1 || len(a.calls) != 0 {
		t.Fatalf("status %d, %q:\n%s", code, a.calls, out)
	}
	if _, err := os.Stat(a.s.adminPath()); err == nil {
		t.Error("saved onto a tmpfs")
	}
}

func TestWizardAdminStep(t *testing.T) {
	marker := "PRIVATE" + " KEY"
	private := "-----BEGIN OPENSSH " + marker + "-----\nc2VjcmV0c2VjcmV0\n-----END OPENSSH " + marker + "-----\n"
	good := newKey(t)
	for name, c := range map[string]struct {
		input string
		code  int
		saved []string
		says  string
	}{
		"skip name":               {"\n", 0, nil, "Skipped."},
		"skip keys":               {"admin\n\n", 0, nil, "Skipped."},
		"bad name then good":      {"root\nadmin\n" + good + "\n\n", 0, []string{good}, "reserved"},
		"system account":          {"daemon\nnobody\nwheel\n", 1, nil, "system account"},
		"one bad line":            {"admin\nrestrict " + good + "\n" + good + "\n\n", 0, []string{good}, "1 line(s) were rejected"},
		"only bad lines":          {"admin\nnonsense\n\n", 1, nil, "no valid key"},
		"duplicates":              {"admin\n" + good + "\n" + good + "\n\n", 0, []string{good}, "Saved"},
		"long line":               {"admin\n" + strings.Repeat("a", 3*maxKeyLine) + "\n" + good + "\n\n", 0, []string{good}, "too long"},
		"no empty line":           {"admin\n" + good + "\n", 1, nil, "ended before the empty line"},
		"cut off":                 {"admin\n" + good, 1, nil, "ended before the empty line"},
		"private key":             {"admin\n" + private, 1, nil, "REFUSED"},
		"private after good keys": {"admin\n" + good + "\n" + private + "\n", 1, nil, "REFUSED"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newApplyWorld(t)
			code, out := session(t, a.s, c.input)
			if code != c.code || !strings.Contains(out, c.says) {
				t.Errorf("status %d, want %d with %q:\n%s", code, c.code, c.says, out)
			}
			if strings.Contains(out, "c2VjcmV0") {
				t.Error("repeated the private key")
			}
			got, err := a.s.loadAdminConfig()
			if c.saved == nil {
				if err == nil {
					t.Errorf("saved %+v", got)
				}
				if len(a.calls) != 0 {
					t.Errorf("ran %q", a.calls)
				}
				a.noDoasRule(t)
			} else if err != nil || !slices.Equal(got.SSHKeys, c.saved) {
				t.Errorf("saved %+v, %v", got, err)
			}
		})
	}
}

func TestWizardDiscardsTheWholePrivateKey(t *testing.T) {
	a := newApplyWorld(t)
	marker := "PRIVATE" + " KEY"
	in := strings.NewReader("admin\n-----BEGIN RSA " + marker + "-----\nProc-Type: 4\n\nabc\n-----END RSA " +
		marker + "-----\nnext\n")
	var out bytes.Buffer
	if code := a.s.main(0, nil, &oneByte{in}, &out, &out); code != 1 {
		t.Fatal("accepted")
	}
	if rest, _ := io.ReadAll(in); string(rest) != "next\n" {
		t.Errorf("left %q in the input", rest)
	}
}

func TestWizardReplacesTheAdmin(t *testing.T) {
	a := newApplyWorld(t)
	a.configure(t, "admin")
	key := newKey(t)
	for _, broken := range []bool{false, true} {
		if broken {
			write(t, a.s.adminPath(), "{", 0o600)
		}
		code, out := session(t, a.s, "y\nadmin2"+map[bool]string{true: "x"}[broken]+"\n"+key+"\n\n")
		if code != 0 {
			t.Fatalf("broken=%v: status %d:\n%s", broken, code, out)
		}
		c, err := a.s.loadAdminConfig()
		if err != nil || !strings.HasPrefix(c.Username, "admin2") || !slices.Equal(c.SSHKeys, []string{key}) {
			t.Fatalf("broken=%v: saved %+v, %v", broken, c, err)
		}
		if !strings.Contains(read(t, a.doasPath()), `"`+c.Username+`"`) {
			t.Error("the doas rule is not for the new admin")
		}
	}
}

func TestBootApply(t *testing.T) {
	run := func(a *applyWorld) (int, string) {
		var out bytes.Buffer
		code := a.s.main(0, []string{"apply"}, strings.NewReader(""), &out, &out)
		return code, out.String()
	}
	a := newApplyWorld(t)
	if code, out := run(a); code != 0 || !strings.Contains(out, "no admin is configured") {
		t.Errorf("unconfigured: %d %q", code, out)
	}
	a.configure(t, "admin")
	if code, out := run(a); code != 0 || out != "swapos-admin: ok user=admin\n" {
		t.Errorf("configured: %d %q", code, out)
	}
	write(t, a.s.adminPath(), "{\"\x1b[2J\":1}", 0o600)
	if code, out := run(a); code != 1 || !strings.Contains(out, "FAILED") || strings.Contains(out, "\x1b") {
		t.Errorf("broken: %d %q", code, out)
	}
	write(t, a.s.mountinfo, rootMount, 0o644)
	if code, out := run(a); code != 0 || !strings.Contains(out, "no data volume") {
		t.Errorf("no data volume: %d %q", code, out)
	}
}
