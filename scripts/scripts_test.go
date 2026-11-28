// Package scripts_test exercises install.sh and uninstall.sh against a
// temporary root directory. Host commands (systemctl, groupadd, getent, nm,
// ...) are replaced by stubs on PATH, so the tests never touch the real system
// or the network.
package scripts_test

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const debianSSHD = `# PAM configuration for the Secure Shell service

# Standard Un*x authentication.
@include common-auth

# Disallow non-root logins when /etc/nologin exists.
account    required     pam_nologin.so

# Standard Un*x authorization.
@include common-account

session [success=ok ignore=ignore module_unknown=ignore default=bad]        pam_selinux.so close
session    required     pam_loginuid.so

# Standard Un*x session setup and teardown.
@include common-session

session    optional     pam_motd.so  motd=/run/motd.dynamic
session [success=ok ignore=ignore module_unknown=ignore default=bad]        pam_selinux.so open

# Standard Un*x password updating.
@include common-password
`

const rhelSSHD = `#%PAM-1.0
auth       substack     password-auth
auth       include      postlogin
account    required     pam_sepermit.so
account    required     pam_nologin.so
account    include      password-auth
password   include      password-auth
session    required     pam_selinux.so close
session    required     pam_loginuid.so
session    required     pam_selinux.so open env_params
session    optional     pam_keyinit.so force revoke
session    include      password-auth
session    include      postlogin
`

const (
	accountLine = "account    required     pam_locker.so"
	sessionLine = "session    optional     pam_locker.so"
	multiarch   = "usr/lib/x86_64-linux-gnu/security"
	releaseVer  = "v1.2.3"
	releaseArch = "locker_1.2.3_linux_amd64.tar.gz"
)

var (
	accountRe = regexp.MustCompile(`(?m)^account\s+required\s+pam_locker\.so(\s.*)?$`)
	sessionRe = regexp.MustCompile(`(?m)^session\s+optional\s+pam_locker\.so\s*$`)
	anyLocker = regexp.MustCompile(`(?m)^[^#\n]*pam_locker\.so`)
)

// stubs maps command names to stub scripts. Each stub appends its argv to
// $STUB_LOG and fails when its "name args" matches $STUB_FAIL.
var stubs = map[string]string{
	"systemctl": `log "$@"
case "$*" in "$STUB_FAIL") exit 1 ;; esac
if [ -n "$STUB_ACTIVE_ONCE" ] && [ "$1" = is-active ]; then
	[ "$(grep -c '^systemctl is-active' "$STUB_LOG")" -le 1 ]
	exit
fi
exit 0`,
	"ldd": `log "$@"
echo "	linux-vdso.so.1 (0x00007ffc)"
echo "	libpam.so.0 => /lib/x86_64-linux-gnu/libpam.so.0 (0x00007f00)"
[ -n "$STUB_LDD_MISSING" ] && echo "$1: /lib/x86_64-linux-gnu/libc.so.6: version \` + "`" + `GLIBC_2.34' not found (required by $1)" >&2
echo "	libc.so.6 => /lib/x86_64-linux-gnu/libc.so.6 (0x00007f01)"`,
	"python3": `log "$@"
if [ "$4" = "import ctypes" ]; then
	[ -z "$STUB_NO_CTYPES" ]
	exit
fi
[ -z "$STUB_DLOPEN_FAIL" ] && exit 0
echo "OSError: $5: cannot open shared object file" >&2
exit 1`,
	"groupadd": `log "$@"; exit 0`,
	"groupdel": `log "$@"; exit 0`,
	"getent":   `log "$@"; [ -n "$STUB_GROUP_EXISTS" ]`,
	"uname":    `echo x86_64`,
	"sleep":    `exit 0`,
	"nm": `log "$@"
[ -n "$STUB_NM_EMPTY" ] && exit 0
echo "0000000000001000 T pam_sm_acct_mgmt"
echo "0000000000001100 T pam_sm_open_session"
echo "0000000000001200 T pam_sm_authenticate"`,
}

// env is one isolated test environment.
type env struct {
	t         *testing.T
	root      string // the --root directory
	artifacts string // a --from-dir directory
	stubDir   string
	stubLog   string
	extraEnv  []string
}

func scriptPath(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newEnv(t *testing.T, sshd string) *env {
	t.Helper()
	for _, c := range []string{"bash", "awk", "od", "tar", "sha256sum", "cmp"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s not available: %v", c, err)
		}
	}
	base := t.TempDir()
	e := &env{
		t:         t,
		root:      filepath.Join(base, "root"),
		artifacts: filepath.Join(base, "artifacts"),
		stubDir:   filepath.Join(base, "stubs"),
		stubLog:   filepath.Join(base, "stub.log"),
	}

	e.write(e.root, "etc/pam.d/sshd", sshd, 0o644)
	e.write(e.root, multiarch+"/pam_unix.so", "unix", 0o644)

	e.write(e.artifacts, "locker", "#!/bin/sh\necho locker\n", 0o755)
	e.write(e.artifacts, "lockerd", "#!/bin/sh\necho lockerd\n", 0o755)
	e.write(e.artifacts, "pam_locker.so", fakeELF(), 0o644)
	e.write(e.artifacts, "service/lockerd.service", "[Service]\nExecStart=/opt/locker/bin/lockerd\n", 0o644)
	e.write(e.artifacts, "config/config.yaml", "log_level: info\n", 0o644)
	un, err := os.ReadFile(scriptPath(t, "uninstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	e.write(e.artifacts, "scripts/uninstall.sh", string(un), 0o755)

	for name, body := range stubs {
		script := fmt.Sprintf("#!/bin/bash\nlog() { echo \"%s $*\" >>\"$STUB_LOG\"; }\n%s\n", name, body)
		e.write(e.stubDir, name, script, 0o755)
	}
	return e
}

// fakeELF returns the header of a little-endian ELF shared object. The
// symbol check is answered by the nm stub.
func fakeELF() string {
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	b[16] = 3 // ET_DYN
	return string(b)
}

func (e *env) write(dir, rel, content string, mode os.FileMode) {
	e.t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) read(rel string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.root, rel))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *env) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(e.root, rel))
	return err == nil
}

func (e *env) log() string {
	b, err := os.ReadFile(e.stubLog)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

// run executes a script with the stub directory first on PATH and returns
// its combined output and exit code.
func (e *env) run(script string, args ...string) (string, int) {
	e.t.Helper()
	cmd := exec.Command("bash", append([]string{scriptPath(e.t, script)}, args...)...)
	cmd.Env = append([]string{
		"PATH=" + e.stubDir + ":/usr/bin:/bin",
		"HOME=" + e.root,
		"TMPDIR=" + e.t.TempDir(),
		"STUB_LOG=" + e.stubLog,
		"LANG=C",
	}, e.extraEnv...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode()
	}
	e.t.Fatalf("running %s: %v", script, err)
	return "", -1
}

func (e *env) install(args ...string) (string, int) {
	e.t.Helper()
	return e.run("install.sh", append([]string{"--root", e.root, "--run-host-commands"}, args...)...)
}

func (e *env) installFromDir(args ...string) (string, int) {
	e.t.Helper()
	return e.install(append([]string{"--from-dir", e.artifacts}, args...)...)
}

func (e *env) uninstall(args ...string) (string, int) {
	e.t.Helper()
	return e.run("uninstall.sh", append([]string{"--root", e.root, "--run-host-commands"}, args...)...)
}

func mustSucceed(t *testing.T, out string, code int) {
	t.Helper()
	if code != 0 {
		t.Fatalf("exit code %d, output:\n%s", code, out)
	}
}

func mustFail(t *testing.T, out string, code int, want string) {
	t.Helper()
	if code == 0 {
		t.Fatalf("expected failure, output:\n%s", out)
	}
	if !strings.Contains(out, want) {
		t.Fatalf("output does not contain %q:\n%s", want, out)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s: mode %o, want %o", path, got, want)
	}
}

func assertPAMLinesOnce(t *testing.T, content string) {
	t.Helper()
	if n := len(accountRe.FindAllString(content, -1)); n != 1 {
		t.Errorf("account line present %d times, want 1:\n%s", n, content)
	}
	if n := len(sessionRe.FindAllString(content, -1)); n != 1 {
		t.Errorf("session line present %d times, want 1:\n%s", n, content)
	}
	if n := len(anyLocker.FindAllString(content, -1)); n != 2 {
		t.Errorf("found %d pam_locker lines, want 2:\n%s", n, content)
	}
}

// lineIndex returns the index of the first line equal to line, or -1.
func lineIndex(content, line string) int {
	for i, l := range strings.Split(content, "\n") {
		if l == line {
			return i
		}
	}
	return -1
}

func TestInstallFromDirLaysOutFiles(t *testing.T) {
	e := newEnv(t, debianSSHD)
	out, code := e.installFromDir()
	mustSucceed(t, out, code)

	files := []struct {
		rel  string
		mode os.FileMode
	}{
		{"opt/locker/bin/locker", 0o755},
		{"opt/locker/bin/lockerd", 0o755},
		{"opt/locker/uninstall.sh", 0o755},
		{"usr/local/bin/lock", 0o755},
		{"usr/local/bin/unlock", 0o755},
		{multiarch + "/pam_locker.so", 0o644},
		{"etc/locker/config.yaml", 0o644},
		{"etc/locker", 0o755},
		{"var/lib/locker", 0o755},
		{"etc/systemd/system/lockerd.service", 0o644},
	}
	for _, f := range files {
		t.Run(f.rel, func(t *testing.T) {
			assertMode(t, filepath.Join(e.root, f.rel), f.mode)
		})
	}

	target, err := os.Readlink(filepath.Join(e.root, "usr/local/bin/locker"))
	if err != nil || target != "/opt/locker/bin/locker" {
		t.Errorf("locker symlink = %q, %v", target, err)
	}
	for _, name := range []string{"lock", "unlock"} {
		want := fmt.Sprintf("exec /opt/locker/bin/locker %s \"$@\"", name)
		if got := e.read("usr/local/bin/" + name); !strings.Contains(got, want) {
			t.Errorf("%s wrapper = %q, want it to contain %q", name, got, want)
		}
	}
	if got := e.read(multiarch + "/pam_locker.so"); got != fakeELF() {
		t.Error("installed module differs from the artifact")
	}

	log := e.log()
	for _, want := range []string{
		"getent group locker",
		"groupadd --system locker",
		"systemctl daemon-reload",
		"systemctl enable lockerd.service",
		"systemctl restart lockerd.service",
		"systemctl is-active --quiet lockerd.service",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("stub log missing %q:\n%s", want, log)
		}
	}
	if !strings.Contains(out, "keep this root shell open") {
		t.Errorf("missing the root shell warning:\n%s", out)
	}
	if !strings.Contains(out, "usermod -aG locker") {
		t.Errorf("missing the group hint:\n%s", out)
	}
}

func TestInstallPAMPlacement(t *testing.T) {
	tests := []struct {
		name         string
		sshd         string
		accountAfter string // the line right after the account line
		sessionAfter string // the line right before the session line
	}{
		{"debian", debianSSHD, "account    required     pam_nologin.so", "@include common-session"},
		{"rhel", rhelSSHD, "account    required     pam_sepermit.so", "session    include      postlogin"},
		{
			"legacy installer lines",
			strings.Replace(strings.Replace(debianSSHD,
				"@include common-auth", "auth    required    pam_locker.so\n@include common-auth", 1),
				"account    required     pam_nologin.so",
				"account    required     pam_nologin.so\naccount    required    pam_locker.so\nsession    required    pam_locker.so", 1),
			"account    required     pam_nologin.so", "@include common-session",
		},
		{
			"existing account line behind a sufficient rule",
			strings.Replace(debianSSHD, "account    required     pam_nologin.so",
				"account    sufficient   pam_succeed_if.so uid < 1000 quiet\naccount    required     pam_nologin.so\naccount required pam_locker.so debug", 1),
			"account    sufficient   pam_succeed_if.so uid < 1000 quiet", "@include common-session",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, tt.sshd)
			out, code := e.installFromDir()
			mustSucceed(t, out, code)
			got := e.read("etc/pam.d/sshd")
			assertPAMLinesOnce(t, got)
			lines := strings.Split(got, "\n")
			a := -1
			for i, l := range lines {
				if accountRe.MatchString(l) {
					a = i
					break
				}
				if strings.HasPrefix(l, "account") || strings.HasPrefix(l, "@include common-account") {
					t.Fatalf("account rule %q comes before pam_locker:\n%s", l, got)
				}
			}
			if a < 0 || lines[a+1] != tt.accountAfter {
				t.Errorf("account line not placed before %q:\n%s", tt.accountAfter, got)
			}
			s := lineIndex(got, sessionLine)
			if s < 1 || lines[s-1] != tt.sessionAfter {
				t.Errorf("session line not placed after %q:\n%s", tt.sessionAfter, got)
			}
			matches, err := filepath.Glob(filepath.Join(e.root, "etc/pam.d/sshd.locker-backup.*"))
			if err != nil || len(matches) != 1 {
				t.Fatalf("backups = %v, %v", matches, err)
			}
			b, err := os.ReadFile(matches[0])
			if err != nil || string(b) != tt.sshd {
				t.Errorf("backup does not hold the original file")
			}
		})
	}
}

func TestInstallIsIdempotent(t *testing.T) {
	e := newEnv(t, debianSSHD)
	e.ok(e.installFromDir())
	first := e.read("etc/pam.d/sshd")
	e.write(e.root, "etc/locker/config.yaml", "log_level: debug\n", 0o644)

	out, code := e.installFromDir()
	mustSucceed(t, out, code)
	if got := e.read("etc/pam.d/sshd"); got != first {
		t.Errorf("second run changed the PAM file:\n%s", got)
	}
	assertPAMLinesOnce(t, e.read("etc/pam.d/sshd"))
	if got := e.read("etc/locker/config.yaml"); got != "log_level: debug\n" {
		t.Errorf("existing config overwritten: %q", got)
	}
	if got := e.read("etc/locker/config.yaml.new"); got != "log_level: info\n" {
		t.Errorf("config.yaml.new = %q", got)
	}
	if !strings.Contains(out, "config.yaml.new") || !strings.Contains(out, "already configured") {
		t.Errorf("unexpected output:\n%s", out)
	}
	matches, err := filepath.Glob(filepath.Join(e.root, "etc/pam.d/sshd.locker-backup.*"))
	if err != nil || len(matches) != 1 {
		t.Errorf("an unchanged re-run should not leave another backup: %v", matches)
	}
}

func TestInstallFailuresLeavePAMUntouched(t *testing.T) {
	tests := []struct {
		name          string
		sshd          string
		env           []string
		setup         func(e *env)
		want          string
		nothingPlaced bool // fails before anything is installed
	}{
		{name: "systemctl restart fails", sshd: debianSSHD, env: []string{"STUB_FAIL=restart lockerd.service"}, want: "could not start lockerd.service"},
		{name: "systemctl enable fails", sshd: debianSSHD, env: []string{"STUB_FAIL=enable lockerd.service"}, want: "could not enable"},
		{name: "service never active", sshd: debianSSHD, env: []string{"STUB_FAIL=is-active --quiet lockerd.service"}, want: "is not active"},
		{name: "module lacks symbols", sshd: debianSSHD, env: []string{"STUB_NM_EMPTY=1"}, want: "does not export pam_sm_acct_mgmt", nothingPlaced: true},
		{
			name: "module is not ELF", sshd: debianSSHD, want: "is not an ELF file", nothingPlaced: true,
			setup: func(e *env) { e.write(e.artifacts, "pam_locker.so", "not a library", 0o644) },
		},
		{
			name: "module is not a shared object", sshd: debianSSHD, want: "is not an ELF shared object", nothingPlaced: true,
			setup: func(e *env) {
				e.write(e.artifacts, "pam_locker.so", strings.Replace(fakeELF(), "\x03", "\x02", 1), 0o644)
			},
		},
		{
			name: "artifact missing", sshd: debianSSHD, want: "artifact missing", nothingPlaced: true,
			setup: func(e *env) {
				if err := os.Remove(filepath.Join(e.artifacts, "lockerd")); err != nil {
					e.t.Fatal(err)
				}
			},
		},
		{
			name: "no PAM module directory", sshd: debianSSHD, want: "could not find the PAM module directory", nothingPlaced: true,
			setup: func(e *env) {
				if err := os.Remove(filepath.Join(e.root, multiarch, "pam_unix.so")); err != nil {
					e.t.Fatal(err)
				}
			},
		},
		{name: "no account stack", sshd: "auth required pam_unix.so\nsession required pam_unix.so\n", want: "could not find an account stack"},
		{name: "module needs a newer glibc", sshd: debianSSHD, env: []string{"STUB_LDD_MISSING=1"}, want: "cannot be loaded on this system", nothingPlaced: true},
		{name: "module fails dlopen", sshd: debianSSHD, env: []string{"STUB_DLOPEN_FAIL=1"}, want: "failed to load with dlopen", nothingPlaced: true},
		{name: "service dies after starting", sshd: debianSSHD, env: []string{"STUB_ACTIVE_ONCE=1"}, want: "stopped right after starting"},
		{
			name: "socket never appears", sshd: debianSSHD, want: "/run/locker/lockerd.sock does not exist",
			setup: func(e *env) {
				e.write(e.artifacts, "service/lockerd.service", "[Service]\nRuntimeDirectory=locker\nExecStart=/opt/locker/bin/lockerd\n", 0o644)
			},
		},
		{
			name: "socket from config never appears", sshd: debianSSHD, want: "/run/custom/l.sock does not exist",
			setup: func(e *env) {
				e.write(e.artifacts, "config/config.yaml", "log_level: info\nsocket_path: \"/run/custom/l.sock\" # comment\n", 0o644)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, tt.sshd)
			e.extraEnv = tt.env
			if tt.setup != nil {
				tt.setup(e)
			}
			out, code := e.installFromDir()
			mustFail(t, out, code, tt.want)
			if got := e.read("etc/pam.d/sshd"); got != tt.sshd {
				t.Errorf("PAM file changed:\n%s", got)
			}
			if tt.nothingPlaced {
				for _, rel := range []string{"opt/locker", "etc/locker", "var/lib/locker", multiarch + "/pam_locker.so"} {
					if e.exists(rel) {
						t.Errorf("%s was installed despite the early failure", rel)
					}
				}
			}
			left, err := filepath.Glob(filepath.Join(e.root, "etc/pam.d/*.locker-new.*"))
			if err != nil || len(left) != 0 {
				t.Errorf("temporary PAM files left behind: %v", left)
			}
		})
	}
}

// makeRelease writes a release archive of the artifacts plus checksums.txt
// into a new directory and returns it.
func makeRelease(t *testing.T, e *env, mutate func(sum string) string) string {
	t.Helper()
	dir := t.TempDir()
	archive := filepath.Join(dir, releaseArch)
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(e.artifacts, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(e.artifacts, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: rel, Mode: int64(info.Mode().Perm()), Size: int64(len(b)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []interface{ Close() error }{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	line := hex.EncodeToString(sum[:]) + "  " + releaseArch
	if mutate != nil {
		line = mutate(line)
	}
	checksums := "0000000000000000000000000000000000000000000000000000000000000000  locker_1.2.3_linux_arm64.tar.gz\n" + line + "\n"
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(checksums), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInstallFromRelease(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skipf("curl not available: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(string) string
		want   string // empty for success
	}{
		{name: "verified"},
		{
			name:   "checksum mismatch",
			mutate: func(l string) string { return strings.Repeat("f", 64) + l[64:] },
			want:   "SHA256 mismatch",
		},
		{
			name:   "archive missing from checksums",
			mutate: func(l string) string { return strings.Replace(l, releaseArch, "other.tar.gz", 1) },
			want:   "checksums.txt has no entry",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			dir := makeRelease(t, e, tt.mutate)
			out, code := e.install("--version", releaseVer, "--base-url", "file://"+dir)
			if tt.want == "" {
				mustSucceed(t, out, code)
				if !strings.Contains(out, "SHA256 verified") {
					t.Errorf("missing verification message:\n%s", out)
				}
				assertPAMLinesOnce(t, e.read("etc/pam.d/sshd"))
				assertMode(t, filepath.Join(e.root, "opt/locker/bin/lockerd"), 0o755)
				return
			}
			mustFail(t, out, code, tt.want)
			for _, rel := range []string{"opt", "etc/locker", "var", "usr/local", "etc/systemd", multiarch + "/pam_locker.so"} {
				if e.exists(rel) {
					t.Errorf("%s exists after an aborted install", rel)
				}
			}
			if got := e.read("etc/pam.d/sshd"); got != debianSSHD {
				t.Errorf("PAM file changed:\n%s", got)
			}
			if e.log() != "" {
				t.Errorf("host commands ran after an aborted install:\n%s", e.log())
			}
		})
	}
}

func TestInstallWorkDirIsRemoved(t *testing.T) {
	e := newEnv(t, debianSSHD)
	tmp := t.TempDir()
	cmd := exec.Command("bash", scriptPath(t, "install.sh"), "--root", e.root, "--from-dir", e.artifacts)
	cmd.Env = []string{"PATH=" + e.stubDir + ":/usr/bin:/bin", "TMPDIR=" + tmp, "STUB_LOG=" + e.stubLog}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	left, err := os.ReadDir(tmp)
	if err != nil || len(left) != 0 {
		t.Errorf("work directory not cleaned up: %v, %v", left, err)
	}
	// Without --run-host-commands no host command may run under --root.
	if log := e.log(); strings.Contains(log, "systemctl") || strings.Contains(log, "group") {
		t.Errorf("host commands ran under --root:\n%s", log)
	}
}

func TestInstallArgumentErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"unknown flag", []string{"--bogus"}, "unknown option"},
		{"base url without version", []string{"--base-url", "file:///nonexistent"}, "--base-url requires --version"},
		{"from-dir with version", []string{"--from-dir", "/nonexistent", "--version", "v1.0.0"}, "cannot be combined"},
		{"bad version", []string{"--version", "latest"}, "invalid --version"},
		{"missing root dir", []string{"--root", "/nonexistent/locker-root"}, "does not exist"},
		{"from-dir missing", []string{"--from-dir", "/nonexistent/locker-artifacts"}, "is not a directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			args := tt.args
			if tt.name != "missing root dir" {
				args = append([]string{"--root", e.root}, args...)
			}
			out, code := e.run("install.sh", args...)
			mustFail(t, out, code, tt.want)
		})
	}
}

func TestScriptsRequireRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; this test would touch the real system")
	}
	for _, script := range []string{"install.sh", "uninstall.sh"} {
		t.Run(script, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			out, code := e.run(script)
			mustFail(t, out, code, "must be run as root")
			if e.log() != "" {
				t.Errorf("commands ran before the root check:\n%s", e.log())
			}
		})
	}
}

// TestScriptsAllowEmptyRoot guards against "${ROOT:?}" expansions. ROOT is
// empty when the scripts run against the real system, where such an
// expansion aborts the script half-way (uninstall.sh used to stop after the
// PAM edit, leaving /opt/locker and the module behind and failing --purge).
// The tests in this file always set --root, so only a source check can catch
// it; the end-to-end suite covers the real-system path.
func TestScriptsAllowEmptyRoot(t *testing.T) {
	guard := regexp.MustCompile(`\$\{ROOT:\?`)
	for _, script := range []string{"install.sh", "uninstall.sh"} {
		t.Run(script, func(t *testing.T) {
			b, err := os.ReadFile(scriptPath(t, script))
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(b), "\n") {
				if guard.MatchString(line) {
					t.Errorf("%s:%d requires a non-empty ROOT, which is empty on a real install: %s",
						script, i+1, strings.TrimSpace(line))
				}
			}
		})
	}
}

func TestUninstall(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantKept    bool
		wantGroupDl bool
	}{
		{name: "default keeps config and state", wantKept: true},
		{name: "purge", args: []string{"--purge"}},
		{name: "remove group", args: []string{"--remove-group"}, wantKept: true, wantGroupDl: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			e.ok(e.installFromDir())
			const login = "auth required pam_unix.so\naccount required pam_unix.so\n# account required pam_locker.so (comment kept)\n"
			e.write(e.root, "etc/pam.d/login", login+accountLine+"\n", 0o644)
			e.write(e.root, "var/lib/locker/locker.lock", "{}", 0o644)
			e.write(e.root, "usr/local/bin/other", "#!/bin/sh\n", 0o755)
			e.extraEnv = []string{"STUB_GROUP_EXISTS=1"}

			out, code := e.uninstall(tt.args...)
			mustSucceed(t, out, code)

			if got := e.read("etc/pam.d/sshd"); got != debianSSHD {
				t.Errorf("sshd PAM file not restored to the original lines:\n%s", got)
			}
			if got := e.read("etc/pam.d/login"); got != login {
				t.Errorf("login PAM file = %q", got)
			}
			for _, f := range []string{"sshd", "login"} {
				m, err := filepath.Glob(filepath.Join(e.root, "etc/pam.d/"+f+".locker-backup.*"))
				if err != nil || len(m) == 0 {
					t.Errorf("no uninstall backup of %s", f)
				}
			}
			for _, rel := range []string{
				"opt/locker", "usr/local/bin/locker", "usr/local/bin/lock", "usr/local/bin/unlock",
				"etc/systemd/system/lockerd.service", multiarch + "/pam_locker.so",
			} {
				if e.exists(rel) {
					t.Errorf("%s still exists", rel)
				}
			}
			for _, rel := range []string{"usr/local/bin/other", multiarch + "/pam_unix.so"} {
				if !e.exists(rel) {
					t.Errorf("%s was removed", rel)
				}
			}
			for _, rel := range []string{"etc/locker/config.yaml", "var/lib/locker/locker.lock"} {
				if e.exists(rel) != tt.wantKept {
					t.Errorf("%s exists = %v, want %v", rel, e.exists(rel), tt.wantKept)
				}
			}
			log := e.log()
			for _, want := range []string{"systemctl stop lockerd.service", "systemctl disable lockerd.service"} {
				if !strings.Contains(log, want) {
					t.Errorf("stub log missing %q", want)
				}
			}
			if got := strings.Contains(log, "groupdel locker"); got != tt.wantGroupDl {
				t.Errorf("groupdel ran = %v, want %v", got, tt.wantGroupDl)
			}

			// A second run succeeds and changes nothing.
			out, code = e.uninstall(tt.args...)
			mustSucceed(t, out, code)
			if got := e.read("etc/pam.d/sshd"); got != debianSSHD {
				t.Errorf("second uninstall changed sshd:\n%s", got)
			}
		})
	}
}

func TestUninstallKeepsForeignShortcuts(t *testing.T) {
	e := newEnv(t, debianSSHD)
	e.write(e.root, "usr/local/bin/lock", "#!/bin/sh\necho someone else's lock\n", 0o755)
	if err := os.Symlink("/usr/bin/other", filepath.Join(e.root, "usr/local/bin/locker")); err != nil {
		t.Fatal(err)
	}
	e.ok(e.uninstall())
	for _, rel := range []string{"usr/local/bin/lock", "usr/local/bin/locker"} {
		if !e.exists(rel) {
			t.Errorf("%s was removed although it does not belong to locker", rel)
		}
	}
}

func TestReinstallAfterUninstall(t *testing.T) {
	e := newEnv(t, debianSSHD)
	e.ok(e.installFromDir())
	e.ok(e.uninstall("--purge"))
	e.ok(e.installFromDir())
	assertPAMLinesOnce(t, e.read("etc/pam.d/sshd"))
	if !e.exists("etc/locker/config.yaml") || e.exists("etc/locker/config.yaml.new") {
		t.Error("fresh config not installed after purge")
	}
}

// ok fails the test unless a script run succeeded.
func (e *env) ok(out string, code int) {
	e.t.Helper()
	mustSucceed(e.t, out, code)
}

func TestInstallWarnsAboutUntrustedConfig(t *testing.T) {
	tests := []struct {
		name string
		mode os.FileMode
		want string
	}{
		{"world writable", 0o666, "writable by group or others (mode 666)"},
		{"group writable", 0o664, "writable by group or others (mode 664)"},
		{"trusted", 0o644, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			e.write(e.root, "etc/locker/config.yaml", "log_level: debug\n", tt.mode)
			out, code := e.installFromDir()
			mustSucceed(t, out, code)
			if tt.want == "" {
				if strings.Contains(out, "WILL BE IGNORED") {
					t.Errorf("unexpected warning:\n%s", out)
				}
			} else if !strings.Contains(out, "WILL BE IGNORED") || !strings.Contains(out, tt.want) {
				t.Errorf("missing warning %q:\n%s", tt.want, out)
			}
			// The file is reported, never changed.
			assertMode(t, filepath.Join(e.root, "etc/locker/config.yaml"), tt.mode)
			if got := e.read("etc/locker/config.yaml"); got != "log_level: debug\n" {
				t.Errorf("config changed: %q", got)
			}
		})
	}
}

func TestInstallSkipsDlopenWithoutCtypes(t *testing.T) {
	e := newEnv(t, debianSSHD)
	e.extraEnv = []string{"STUB_NO_CTYPES=1", "STUB_DLOPEN_FAIL=1"}
	out, code := e.installFromDir()
	mustSucceed(t, out, code)
	if !strings.Contains(out, "no ctypes module") {
		t.Errorf("missing the ctypes skip notice:\n%s", out)
	}
	if !accountRe.MatchString(e.read("etc/pam.d/sshd")) {
		t.Errorf("PAM was not configured:\n%s", e.read("etc/pam.d/sshd"))
	}
}

func TestInstallWarnsAboutCustomBaseURL(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skipf("curl not available: %v", err)
	}
	e := newEnv(t, debianSSHD)
	dir := makeRelease(t, e, nil)
	e.extraEnv = []string{"LOCKER_RELEASE_BASE_URL=file://" + dir}
	out, code := e.install("--version", releaseVer)
	mustSucceed(t, out, code)
	if !strings.Contains(out, "non-default location") {
		t.Errorf("missing the base URL warning:\n%s", out)
	}
}

func TestInstallChecksSocket(t *testing.T) {
	e := newEnv(t, debianSSHD)
	e.write(e.artifacts, "service/lockerd.service", "[Service]\nRuntimeDirectory=locker\nExecStart=/opt/locker/bin/lockerd\n", 0o644)
	e.listen("run/locker/lockerd.sock")
	out, code := e.installFromDir()
	mustSucceed(t, out, code)
	if !strings.Contains(out, "listening on /run/locker/lockerd.sock") {
		t.Errorf("socket not checked:\n%s", out)
	}
}

// listen creates a listening unix socket at rel under the install root.
func (e *env) listen(rel string) {
	e.t.Helper()
	path := filepath.Join(e.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	// Socket paths are limited to about 108 bytes, so bind in a short
	// directory and link to it; the script's -S test follows the link.
	short, err := os.MkdirTemp("", "lk")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = os.RemoveAll(short) })
	l, err := net.Listen("unix", filepath.Join(short, "s"))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = l.Close() })
	if err := os.Symlink(filepath.Join(short, "s"), path); err != nil {
		e.t.Fatal(err)
	}
}

func TestInstallChecksPAMFileFirst(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(e *env)
		args    []string
		want    string
		success bool
	}{
		{
			name: "symlink",
			setup: func(e *env) {
				e.write(e.root, "etc/pam.d/shared", debianSSHD, 0o644)
				e.remove("etc/pam.d/sshd")
				if err := os.Symlink("shared", filepath.Join(e.root, "etc/pam.d/sshd")); err != nil {
					e.t.Fatal(err)
				}
			},
			want: "is a symlink",
		},
		{name: "missing", setup: func(e *env) { e.remove("etc/pam.d/sshd") }, want: "not found"},
		{name: "missing with --skip-pam", setup: func(e *env) { e.remove("etc/pam.d/sshd") }, args: []string{"--skip-pam"}, success: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			tt.setup(e)
			out, code := e.installFromDir(tt.args...)
			if tt.success {
				mustSucceed(t, out, code)
				return
			}
			mustFail(t, out, code, tt.want)
			if e.exists("opt/locker") || strings.Contains(e.log(), "systemctl") {
				t.Errorf("installation started before the PAM file was checked")
			}
			if tt.name == "symlink" {
				fi, err := os.Lstat(filepath.Join(e.root, "etc/pam.d/sshd"))
				if err != nil || fi.Mode()&os.ModeSymlink == 0 {
					t.Errorf("sshd is no longer a symlink")
				}
				if got := e.read("etc/pam.d/shared"); got != debianSSHD {
					t.Errorf("symlink target changed:\n%s", got)
				}
			}
		})
	}
}

func (e *env) remove(rel string) {
	e.t.Helper()
	if err := os.Remove(filepath.Join(e.root, rel)); err != nil {
		e.t.Fatal(err)
	}
}

func TestUninstallPAMEdgeCases(t *testing.T) {
	e := newEnv(t, debianSSHD)
	e.ok(e.installFromDir())

	// A look-alike module name is not a pam_locker line.
	const lookalike = "session optional pam_locker.so.bak\nauth required pam_unix.so\n"
	e.write(e.root, "etc/pam.d/other", lookalike, 0o644)
	// A symlinked service file is edited through the link.
	e.write(e.root, "etc/pam-shared/login", "auth required pam_unix.so\n"+accountLine+"\n", 0o644)
	if err := os.Symlink("/etc/pam-shared/login", filepath.Join(e.root, "etc/pam.d/login")); err != nil {
		t.Fatal(err)
	}

	out, code := e.uninstall()
	mustSucceed(t, out, code)
	if got := e.read("etc/pam.d/other"); got != lookalike {
		t.Errorf("look-alike line removed: %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(e.root, "etc/pam.d/other.locker-backup.*")); len(m) != 0 {
		t.Errorf("look-alike file was backed up as if it had changed: %v", m)
	}
	fi, err := os.Lstat(filepath.Join(e.root, "etc/pam.d/login"))
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("etc/pam.d/login is no longer a symlink")
	}
	if got := e.read("etc/pam-shared/login"); got != "auth required pam_unix.so\n" {
		t.Errorf("symlink target not cleaned: %q", got)
	}
	if e.exists(multiarch + "/pam_locker.so") {
		t.Error("module not removed")
	}
}

func TestUninstallKeepsModuleWithVendorReferences(t *testing.T) {
	e := newEnv(t, debianSSHD)
	e.ok(e.installFromDir())
	e.write(e.root, "usr/lib/pam.d/vendor", accountLine+"\n", 0o644)

	out, code := e.uninstall()
	mustSucceed(t, out, code)
	if !strings.Contains(out, "/usr/lib/pam.d/vendor") || !strings.Contains(out, "keeping pam_locker.so") {
		t.Errorf("missing the vendor reference warning:\n%s", out)
	}
	if !e.exists(multiarch + "/pam_locker.so") {
		t.Error("module removed although a vendor PAM file still loads it")
	}
	if got := e.read("usr/lib/pam.d/vendor"); got != accountLine+"\n" {
		t.Errorf("vendor file edited: %q", got)
	}
	if got := e.read("etc/pam.d/sshd"); got != debianSSHD {
		t.Errorf("sshd not cleaned:\n%s", got)
	}
}

const legacyConfig = `---
lock_file_location: "/var/lib/locker.lock"
log_level: "info"
fail_open: true
grpc_address: "localhost:5128"
bypass_users: ['root', 'alice']
bypass_groups: ['admin']
`

func TestInstallMigratesLegacyConfig(t *testing.T) {
	const socketDefault = "socket_path: \"/run/locker/lockerd.sock\"\n"
	tests := []struct {
		name       string
		existing   string
		newDefault string
		migrated   bool
	}{
		{"v0.1.x config", legacyConfig, socketDefault, true},
		{"current config", socketDefault + "bypass_users: [root, bob]\n", socketDefault, false},
		// Before the socket change the default still has grpc_address, so an
		// existing grpc_address config is not legacy.
		{"default still uses grpc_address", legacyConfig, "grpc_address: \"localhost:5128\"\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			e.write(e.artifacts, "config/config.yaml", tt.newDefault, 0o644)
			e.write(e.root, "etc/locker/config.yaml", tt.existing, 0o644)
			e.listen("run/locker/lockerd.sock")
			out, code := e.installFromDir()
			mustSucceed(t, out, code)

			backups, err := filepath.Glob(filepath.Join(e.root, "etc/locker/config.yaml.v0-backup.*"))
			if err != nil {
				t.Fatal(err)
			}
			if !tt.migrated {
				if got := e.read("etc/locker/config.yaml"); got != tt.existing {
					t.Errorf("config changed: %q", got)
				}
				if len(backups) != 0 || strings.Contains(out, "Migrated") {
					t.Errorf("config migrated unexpectedly:\n%s", out)
				}
				if !e.exists("etc/locker/config.yaml.new") {
					t.Error("config.yaml.new not written")
				}
				return
			}
			if got := e.read("etc/locker/config.yaml"); got != tt.newDefault {
				t.Errorf("new default not installed: %q", got)
			}
			assertMode(t, filepath.Join(e.root, "etc/locker/config.yaml"), 0o644)
			if len(backups) != 1 {
				t.Fatalf("backups = %v", backups)
			}
			b, err := os.ReadFile(backups[0])
			if err != nil || string(b) != tt.existing {
				t.Errorf("backup does not hold the old config: %q, %v", b, err)
			}
			for _, want := range []string{"Migrated the v0.1.x config", "never", "bypass_users", filepath.Base(backups[0])} {
				if !strings.Contains(out, want) {
					t.Errorf("notice missing %q:\n%s", want, out)
				}
			}
			if e.exists("etc/locker/config.yaml.new") {
				t.Error("config.yaml.new written although the config was replaced")
			}

			// A second run keeps the migrated config.
			out, code = e.installFromDir()
			mustSucceed(t, out, code)
			if strings.Contains(out, "Migrated") {
				t.Errorf("migrated twice:\n%s", out)
			}
		})
	}
}

func TestCheckGlibc(t *testing.T) {
	tests := []struct {
		name     string
		versions string // GLIBC versions the stubbed objdump reports
		max      string
		wantFail bool
	}{
		{"old enough", "2.2.5 2.3.2 2.17", "2.28", false},
		{"at the floor", "2.2.5 2.28", "2.28", false},
		{"too new", "2.2.5 2.34", "2.28", true},
		{"version sort, not string sort", "2.3.2 2.9", "2.10", false},
		{"no glibc symbols", "", "2.28", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, debianSSHD)
			var body strings.Builder
			for _, v := range strings.Fields(tt.versions) {
				fmt.Fprintf(&body, "echo '0000000000000000      DF *UND*	0000000000000000 (GLIBC_%s) sym'\n", v)
			}
			e.write(e.stubDir, "objdump", "#!/bin/sh\n"+body.String(), 0o755)
			lib := filepath.Join(e.artifacts, "pam_locker.so")
			out, code := e.run("check-glibc.sh", lib, tt.max)
			if tt.wantFail {
				mustFail(t, out, code, "newer than the supported floor")
			} else {
				mustSucceed(t, out, code)
			}
		})
	}
}
