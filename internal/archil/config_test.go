package archil

import (
	"os"
	"path/filepath"
	"testing"
)

// The key is found where the archil CLI keeps it on each platform.
func TestConfigDirMatchesTheCLI(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, c := range []struct {
		goos string
		env  map[string]string
		want string
	}{
		{"linux", nil, "/h/.config/archil/disk"},
		{"linux", map[string]string{"XDG_CONFIG_HOME": "/x"}, "/x/archil/disk"},
		{"darwin", nil, "/h/Library/Application Support/Archil/disk"},
		{"darwin", map[string]string{"ARCHIL_DISK_CONFIG_DIR": "/d"}, "/d"},
		{"windows", map[string]string{"APPDATA": "/a"}, filepath.Join("/a", "Archil", "disk")},
	} {
		if got := ConfigDir(env(c.env), c.goos, "/h"); got != c.want {
			t.Errorf("%s %v: %s, want %s", c.goos, c.env, got, c.want)
		}
	}
}

// A profile name is escaped in its key file's name as the CLI escapes it.
func TestFromCLIProfileReadsAnEscapedProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ARCHIL_API_KEY", "")
	t.Setenv("ARCHIL_DISK_CONFIG_DIR", dir)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "credentials"), 0o700))
	must(os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"currentProfile":"me/work","profiles":{"me/work":{"region":"aws-us-east-1"}}}`), 0o600))
	must(os.WriteFile(filepath.Join(dir, "credentials", "me%2Fwork.key"), []byte("key-x\n"), 0o600))
	if _, region, err := FromCLIProfile(""); err != nil || region != "aws-us-east-1" {
		t.Fatalf("FromCLIProfile = %q, %v", region, err)
	}
}
