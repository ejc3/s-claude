package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, p, body string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(body), 0o644))
}

// deliver stages src as sendCode does and runs the sandbox side locally, into dest.
func deliver(t *testing.T, src folderInfo, dest string) error {
	t.Helper()
	stage := t.TempDir()
	if err := stageCode(src, stage); err != nil {
		return err
	}
	return pipeTo(exec.Command("tar", "-C", stage, "-cf", "-", "."), exec.Command("bash", "-c", applyScript(dest, src)))
}

func files(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if fi.IsDir() && rel == ".git" {
			return filepath.SkipDir
		}
		if !fi.IsDir() {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func TestSendCodeRepositoryWithCommits(t *testing.T) {
	repo := t.TempDir()
	run(t, repo, "git", "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "a.txt"), "one\n")
	write(t, filepath.Join(repo, ".gitignore"), "secret.env\n")
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-q", "-m", "init")
	write(t, filepath.Join(repo, "a.txt"), "two\n")        // uncommitted change
	write(t, filepath.Join(repo, "new.txt"), "n\n")        // untracked
	write(t, filepath.Join(repo, "secret.env"), "TOKEN\n") // ignored
	src, err := describeFolder(repo)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "repo")
	if err := deliver(t, src, dest); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(files(t, dest), " "); got != ".gitignore a.txt new.txt" {
		t.Fatalf("files: %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "a.txt")); string(b) != "two\n" {
		t.Fatalf("a.txt = %q", b)
	}
	if head := run(t, dest, "git", "rev-parse", "HEAD"); head != src.commit {
		t.Fatalf("HEAD %s, want %s", head, src.commit)
	}
}

// A repository with no commit yet used to fall through to copying the whole folder, .git and
// ignored files included.
func TestSendCodeRepositoryWithoutCommits(t *testing.T) {
	repo := t.TempDir()
	run(t, repo, "git", "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, ".gitignore"), ".env\n")
	write(t, filepath.Join(repo, "a.txt"), "a\n")
	write(t, filepath.Join(repo, ".env"), "TOKEN\n")
	run(t, repo, "git", "add", "a.txt")
	write(t, filepath.Join(repo, "b.txt"), "b\n")
	run(t, repo, "git", "config", "credential.helper", "store")
	src, err := describeFolder(repo)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "repo")
	if err := deliver(t, src, dest); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(files(t, dest), " "); got != ".gitignore a.txt b.txt" {
		t.Fatalf("files: %s", got)
	}
	if cfg, _ := os.ReadFile(filepath.Join(dest, ".git", "config")); strings.Contains(string(cfg), "credential") {
		t.Fatal("the local .git/config was copied")
	}
	if b := run(t, dest, "git", "symbolic-ref", "--short", "HEAD"); b != "main" {
		t.Fatalf("branch %s", b)
	}
}

func TestSendCodePlainFolderSkipsSecrets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "proj")
	write(t, filepath.Join(dir, "main.go"), "package main\n")
	write(t, filepath.Join(dir, ".env"), "TOKEN\n")
	write(t, filepath.Join(dir, ".ssh", "id_ed25519"), "KEY\n")
	write(t, filepath.Join(dir, "sub", ".claude", ".credentials.json"), "{}\n")
	write(t, filepath.Join(dir, "certs", "server.pem"), "PEM\n")
	src, err := describeFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "proj")
	if err := deliver(t, src, dest); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(files(t, dest), " "); got != "main.go" {
		t.Fatalf("files: %s", got)
	}
}

func TestDescribeFolderRefusesHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home", "me")
	must(t, os.MkdirAll(filepath.Join(home, "proj"), 0o755))
	t.Setenv("HOME", home)
	for _, f := range []string{home, filepath.Dir(home)} {
		if _, err := describeFolder(f); err == nil || !strings.Contains(err.Error(), "home folder") {
			t.Errorf("describeFolder(%s) = %v, want a refusal", f, err)
		}
	}
	link := filepath.Join(t.TempDir(), "link-to-home")
	must(t, os.Symlink(home, link))
	if _, err := describeFolder(link); err == nil {
		t.Error("a link to the home folder was not refused")
	}
	if _, err := describeFolder(filepath.Join(home, "proj")); err != nil {
		t.Errorf("a project folder under home was refused: %v", err)
	}
}

// A broken upload must fail the copy, not leave Claude to start in an empty folder.
func TestApplyScriptFailsOnBadUpload(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "repo")
	cmd := exec.Command("bash", "-c", applyScript(dest, folderInfo{git: true, commit: "abc", branch: "main"}))
	cmd.Stdin = strings.NewReader("not a tarball")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("a corrupt upload was reported as success:\n%s", out)
	}
}

// A nested repository in a repository with no commit is listed by git as a directory; its
// contents, ignored files included, must not come along.
func TestSendCodeNestedRepositoryNotRecursed(t *testing.T) {
	repo := t.TempDir()
	run(t, repo, "git", "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "a.txt"), "a\n")
	inner := filepath.Join(repo, "inner")
	must(t, os.MkdirAll(inner, 0o755))
	run(t, inner, "git", "init", "-q")
	write(t, filepath.Join(inner, ".gitignore"), "secret\n")
	write(t, filepath.Join(inner, "secret"), "TOKEN\n")
	src, err := describeFolder(repo)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "repo")
	if err := deliver(t, src, dest); err != nil {
		t.Fatal(err)
	}
	for _, f := range files(t, dest) {
		if strings.Contains(f, "secret") {
			t.Fatalf("copied %s from inside the nested repository", f)
		}
	}
}
