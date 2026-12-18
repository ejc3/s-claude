package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ejc3/s-claude/internal/registry"
	"github.com/ejc3/s-claude/internal/sshx"
)

type folderInfo struct {
	top    string // repository top level (or the folder itself)
	git    bool
	branch string
	commit string
}

func gitOut(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

// secretNames are files and folders never copied from a folder that is not a git repository:
// credentials and the like that commonly sit in a project or home folder.
var secretNames = []string{
	".git", ".claude", ".claude.json", ".ssh", ".gnupg", ".aws", ".azure", ".config", ".docker",
	".kube", ".netrc", ".git-credentials", ".npmrc", ".pypirc", ".env", ".env.*", "*.pem", "*.key",
	"id_rsa*", "id_ed25519*", "node_modules", "target", ".venv",
}

func describeFolder(folder string) (folderInfo, error) {
	st, err := os.Stat(folder)
	if err != nil {
		return folderInfo{}, err
	}
	if !st.IsDir() {
		return folderInfo{}, fmt.Errorf("%s is not a folder", folder)
	}
	gitCmd := exec.Command("git", "-C", folder, "rev-parse", "--show-toplevel")
	gitCmd.Env = append(os.Environ(), "LC_ALL=C") // the message below is read
	out, err := gitCmd.CombinedOutput()
	if err != nil {
		if !strings.Contains(string(out), "not a git repository") {
			return folderInfo{}, fmt.Errorf("git rev-parse in %s: %v: %s", folder, err, strings.TrimSpace(string(out)))
		}
		if err := safeToCopy(folder); err != nil {
			return folderInfo{}, err
		}
		return folderInfo{top: folder}, nil
	}
	top := strings.TrimSpace(string(out))
	// A repository at the home folder (dotfiles in ~/.git, say) would copy every file in it.
	if err := safeToCopy(top); err != nil {
		return folderInfo{}, err
	}
	fi := folderInfo{top: top, git: true}
	if c, err := gitOut(top, "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		fi.commit = c
	}
	if b, err := gitOut(top, "symbolic-ref", "--short", "-q", "HEAD"); err == nil && b != "" {
		fi.branch = b
	} else {
		fi.branch = "s-claude"
	}
	return fi, nil
}

// safeToCopy refuses folders that hold a whole home folder (and with it, logins and keys).
func safeToCopy(folder string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// Compare real paths: a link to the home folder is the home folder.
	if r, err := filepath.EvalSymlinks(folder); err == nil {
		folder = r
	}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	if !filepath.IsAbs(folder) {
		return fmt.Errorf("refusing to copy %s: not an absolute path", folder)
	}
	rel, err := filepath.Rel(folder, home)
	if err != nil {
		return fmt.Errorf("refusing to copy %s: %v", folder, err)
	}
	if folder == "/" || rel == "." || !strings.HasPrefix(rel, "..") {
		return fmt.Errorf("refusing to copy %s: it holds your home folder; start from a project folder", folder)
	}
	return nil
}

// packFolder writes the tarball of a folder that is not a git repository, without secretNames.
func packFolder(top, out string) error {
	args := []string{"-C", top}
	for _, n := range secretNames {
		args = append(args, "--exclude="+n)
	}
	args = append(args, "-cf", out, ".")
	tc := exec.Command("tar", args...)
	tc.Env = append(os.Environ(), "COPYFILE_DISABLE=1") // macOS: no ._ files
	if b, err := tc.CombinedOutput(); err != nil {
		return fmt.Errorf("packing %s: %v: %s", top, err, b)
	}
	return nil
}

// packFiles writes a tarball of the repository's tracked and untracked, not ignored files
// (others only, or tracked too), as git lists them.
func packFiles(top, out string, tracked bool) error {
	list := "git ls-files -z --others --exclude-standard"
	if tracked {
		list = "git ls-files -z --cached --others --exclude-standard"
	}
	// --no-recursion: git lists files; a directory it lists (a submodule or a nested repository)
	// must not pull in everything under it, ignored files included.
	cmd := exec.Command("bash", "-c", "set -euo pipefail; "+list+" | tar --null --no-recursion -T - -cf "+sshx.Quote(out))
	cmd.Dir = top
	cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1") // macOS: no ._ files
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("packing files of %s: %v: %s", top, err, b)
	}
	return nil
}

// applyScript is the sandbox side of sendCode: it unpacks the staging tarball
// next to the session's folder and builds the folder from it. Any failure fails the whole script.
func applyScript(remote string, src folderInfo) string {
	var body string
	switch {
	case src.git && src.commit != "":
		body = fmt.Sprintf(`git init -q "$r"; cd "$r"
git fetch -q "$d/repo.bundle" HEAD
git checkout -q -B %[1]s FETCH_HEAD
test "$(git rev-parse HEAD)" = %[2]s
if [ -s "$d/changes.patch" ]; then git apply --whitespace=nowarn "$d/changes.patch"; fi
if [ -s "$d/files.tar" ]; then tar -xf "$d/files.tar"; fi`, sshx.Quote(src.branch), sshx.Quote(src.commit))
	case src.git:
		// A repository with no commit yet: its files, in a new repository on the same branch.
		body = fmt.Sprintf(`git init -q "$r"; cd "$r"
git symbolic-ref HEAD %[1]s
tar -xf "$d/files.tar"`, sshx.Quote("refs/heads/"+src.branch))
	default:
		body = `mkdir -p "$r"; tar -xf "$d/folder.tar" -C "$r"`
	}
	return fmt.Sprintf(`set -eu
r=%s; d="$r.s-claude-in"
rm -rf "$d"; mkdir -p "$d"; tar -x -C "$d"
%s
rm -rf "$d"`, sshx.Quote(remote), body)
}

// stageCode writes what sendCode sends into the folder stage.
func stageCode(src folderInfo, stage string) error {
	switch {
	case src.git && src.commit != "":
		if out, err := exec.Command("git", "-C", src.top, "bundle", "create", "-q", filepath.Join(stage, "repo.bundle"), "HEAD").CombinedOutput(); err != nil {
			return fmt.Errorf("git bundle: %v: %s", err, out)
		}
		// The working tree as it is (staged or not) against HEAD, in git's plain format whatever
		// the user's diff settings.
		patch, err := exec.Command("git", "-C", src.top, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "HEAD", "--binary").Output()
		if err != nil {
			return fmt.Errorf("git diff: %w", err)
		}
		if err := os.WriteFile(filepath.Join(stage, "changes.patch"), patch, 0o600); err != nil {
			return err
		}
		return packFiles(src.top, filepath.Join(stage, "files.tar"), false)
	case src.git:
		return packFiles(src.top, filepath.Join(stage, "files.tar"), true)
	}
	return packFolder(src.top, filepath.Join(stage, "folder.tar"))
}

// sendCode copies the folder into the sandbox: for a git repository, the current commit with its
// history as a bundle, uncommitted changes to tracked files as a patch, and untracked files that
// are not ignored (for a repository with no commit yet, its tracked and untracked files);
// otherwise the folder as a tarball without credential files. No credential goes with it.
func (e *Env) sendCode(ctx context.Context, s *registry.Session, src folderInfo) error {
	stage, err := os.MkdirTemp("", "s-claude-send-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := stageCode(src, stage); err != nil {
		return err
	}
	pack := exec.CommandContext(ctx, "tar", "-C", stage, "-cf", "-", ".")
	ssh, err := sshx.Command(ctx, e.Cfg, s.Name, []string{"-T", "-o", "BatchMode=yes"}, applyScript(RemoteDir(s), src))
	if err != nil {
		return err
	}
	return pipeTo(pack, ssh)
}

// Pull fetches the session's branch into the local repository as refs/remotes/s-claude/<name>.
func (e *Env) Pull(ctx context.Context, s *registry.Session) (string, error) {
	if s.Branch == "" {
		return "", fmt.Errorf("%s was not started from a git repository", s.Name)
	}
	cfg, err := sshx.ConfigFile(e.Cfg)
	if err != nil {
		return "", err
	}
	ref := "refs/remotes/s-claude/" + s.Name
	cmd := exec.CommandContext(ctx, "git", "-C", s.Folder, "fetch", "--", sshx.Host(s.Name)+":"+RemoteDir(s), "+refs/heads/"+s.Branch+":"+ref)
	cmd.Env = append(os.Environ(), "GIT_SSH_COMMAND=ssh -o BatchMode=yes -F "+sshx.Quote(cfg))
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git fetch from %s: %v: %s", s.Name, err, strings.TrimSpace(string(out)))
	}
	return "s-claude/" + s.Name, nil
}
