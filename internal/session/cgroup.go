package session

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DefaultProcDir is the directory ForPID reads process information from.
const DefaultProcDir = "/proc"

// maxCgroupFileSize caps how much of a /proc/<pid>/cgroup file is read.
const maxCgroupFileSize = 64 << 10

// ErrNoSession is returned (wrapped) by ForPID and FromCgroup when the process is not part of a logind session,
// for example because it runs from cron, from a system service or in the user manager (user@<uid>.service).
var ErrNoSession = errors.New("process is not in a login session")

// ErrMalformedCgroup is returned (wrapped) by FromCgroup when the cgroup data cannot be parsed or names more than
// one session.
var ErrMalformedCgroup = errors.New("malformed cgroup data")

// scopePattern matches the cgroup path component of a logind session scope, such as "session-3.scope" or
// "session-c12.scope".
var scopePattern = regexp.MustCompile(`^session-(c?[0-9]{1,16})\.scope$`)

// ForPID returns the logind session ID of process pid, read from <procDir>/<pid>/cgroup. An empty procDir means
// DefaultProcDir. It returns an error wrapping ErrNoSession when the process is not in a session and one wrapping
// fs.ErrNotExist when the process no longer exists.
func ForPID(procDir string, pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	if procDir == "" {
		procDir = DefaultProcDir
	}
	f, err := os.Open(filepath.Join(procDir, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("process %d: %w", pid, err)
		}
		return "", fmt.Errorf("read cgroup of process %d: %w", pid, err)
	}
	defer func() {
		_ = f.Close() // The file was only read; a close error cannot lose data.
	}()
	id, err := FromCgroup(io.LimitReader(f, maxCgroupFileSize))
	if err != nil {
		return "", fmt.Errorf("process %d: %w", pid, err)
	}
	return id, nil
}

// FromCgroup returns the logind session ID named by cgroup data in the format of /proc/<pid>/cgroup. Both cgroup
// v2 ("0::/user.slice/user-1000.slice/session-3.scope") and v1 or hybrid hierarchies ("1:name=systemd:/...",
// "4:pids:/...") are understood: every line is "<hierarchy-id>:<controllers>:<path>" and the session is the path
// component "session-<id>.scope". Lines that name no session are ignored, because v1 controllers such as cpuset
// often sit at the root. It returns an error wrapping ErrNoSession when no line names a session, and one wrapping
// ErrMalformedCgroup when the data is empty, a line is not in that format or two lines name different sessions.
func FromCgroup(r io.Reader) (string, error) {
	var found string
	sc := bufio.NewScanner(r)
	lines := 0
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines++
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 || !strings.HasPrefix(parts[2], "/") {
			return "", fmt.Errorf("%w: line %d: %q", ErrMalformedCgroup, lines, line)
		}
		if _, err := strconv.ParseUint(parts[0], 10, 32); err != nil {
			return "", fmt.Errorf("%w: line %d: hierarchy id %q", ErrMalformedCgroup, lines, parts[0])
		}
		id := sessionInPath(parts[2])
		if id == "" {
			continue
		}
		if found != "" && found != id {
			return "", fmt.Errorf("%w: cgroups name sessions %s and %s", ErrMalformedCgroup, found, id)
		}
		found = id
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrMalformedCgroup, err)
	}
	if lines == 0 {
		return "", fmt.Errorf("%w: empty cgroup data", ErrMalformedCgroup)
	}
	if found == "" {
		return "", ErrNoSession
	}
	return found, nil
}

// sessionInPath returns the ID of the session scope named by a component of the cgroup path p, or "" if there is
// none.
func sessionInPath(p string) string {
	for _, comp := range strings.Split(p, "/") {
		if m := scopePattern.FindStringSubmatch(comp); m != nil && sessionIDPattern.MatchString(m[1]) {
			return m[1]
		}
	}
	return ""
}
