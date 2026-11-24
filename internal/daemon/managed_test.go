package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func managedCfg(t *testing.T) (*Config, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "claude-code")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	c := Defaults()
	c.SwaposBinary = "/usr/bin/swapos"
	c.Hooks.Delivery = DeliveryManaged
	c.ManagedSettings = filepath.Join(dir, "managed-settings.json")
	return &c, c.ManagedSettings
}

func writeManaged(t *testing.T, c *Config, mode os.FileMode) {
	t.Helper()
	s, err := c.ManagedSettingsJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.ManagedSettings, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.ManagedSettings, mode); err != nil {
		t.Fatal(err)
	}
}

func TestManagedDeliveryPassesNoFlagSettings(t *testing.T) {
	c, _ := managedCfg(t)
	if s, err := c.Settings(); s != "" || err != nil {
		t.Fatalf("Settings() = %q, %v; want empty in managed mode", s, err)
	}
}

func TestManagedSettingsJSON(t *testing.T) {
	c, _ := managedCfg(t)
	s, err := c.ManagedSettingsJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{`"allowManagedHooksOnly": true`, `"disableAllHooks": false`,
		`/usr/bin/swapos hook pretooluse`, `/usr/bin/swapos hook posttooluse`} {
		if !strings.Contains(s, w) {
			t.Errorf("missing %q in\n%s", w, s)
		}
	}
	c.Hooks = Hooks{Delivery: DeliveryManaged}
	if _, err := c.ManagedSettingsJSON(); err == nil {
		t.Error("no enabled hook must be refused")
	}
}

func TestVerifyManaged(t *testing.T) {
	uid := uint32(os.Getuid())
	t.Run("ok", func(t *testing.T) {
		c, _ := managedCfg(t)
		writeManaged(t, c, 0o644)
		if err := c.verifyManaged(uid); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("flag mode skips the check", func(t *testing.T) {
		c, _ := managedCfg(t)
		c.Hooks.Delivery = DeliveryFlag
		if err := c.VerifyManaged(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		c, _ := managedCfg(t)
		if err := c.verifyManaged(uid); err == nil {
			t.Fatal("missing file must be refused")
		}
	})
	t.Run("wrong owner", func(t *testing.T) {
		c, _ := managedCfg(t)
		writeManaged(t, c, 0o644)
		if err := c.verifyManaged(uid + 1); err == nil || !strings.Contains(err.Error(), "owned by") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("group or world writable file", func(t *testing.T) {
		c, _ := managedCfg(t)
		writeManaged(t, c, 0o666)
		if err := c.verifyManaged(uid); err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("writable directory", func(t *testing.T) {
		c, p := managedCfg(t)
		writeManaged(t, c, 0o644)
		if err := os.Chmod(filepath.Dir(p), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := c.verifyManaged(uid); err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("symlink is resolved and checked", func(t *testing.T) {
		c, p := managedCfg(t)
		real := filepath.Join(t.TempDir(), "real.json")
		s, _ := c.ManagedSettingsJSON()
		if err := os.WriteFile(real, []byte(s), 0o666); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(real, 0o666)
		if err := os.Symlink(real, p); err != nil {
			t.Fatal(err)
		}
		if err := c.verifyManaged(uid); err == nil {
			t.Fatal("a writable symlink target must be refused")
		}
	})
	for name, body := range map[string]string{
		"not json":                  `{`,
		"allowManagedHooksOnly off": `{"allowManagedHooksOnly":false,"hooks":{}}`,
		"disableAllHooks on":        `{"allowManagedHooksOnly":true,"disableAllHooks":true,"hooks":{}}`,
		"hooks differ":              `{"allowManagedHooksOnly":true,"hooks":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, p := managedCfg(t)
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := c.verifyManaged(uid); err == nil {
				t.Fatal("must be refused")
			}
		})
	}
}

func TestDeliveryValidation(t *testing.T) {
	c := Defaults()
	c.StateDir, c.Socket, c.SessionStore, c.LogsDir, c.SwaposBinary = "/s", "/s/x", "/s/a", "/s/l", "/usr/bin/swapos"
	c.Hooks.Delivery = "carrier-pigeon"
	if err := c.Validate(); err == nil {
		t.Fatal("unknown delivery must be refused")
	}
	c.Hooks.Delivery = DeliveryManaged
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
