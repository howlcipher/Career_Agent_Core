package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/howlcipher/Career_Agent_Core/pkg/security"
)

const DataRootEnv = "CAREER_AGENT_DATA_ROOT"

var applicantIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ApplicantPaths enumerates all isolated private paths for one applicant.
type ApplicantPaths struct {
	DataRoot     string
	ApplicantID  string
	Root         string
	ConfigPath   string
	DBPath       string
	ArtifactsDir string
	StagingDir   string
	ApprovalsDir string
	BrowserDir   string
	CacheDir     string
	LogsDir      string
	BackupsDir   string
	SecretsPath  string
	LockPath     string
}

// ResolveDataRoot resolves the storage root strictly outside the repository
// checkout: explicit flag > CAREER_AGENT_DATA_ROOT > XDG_DATA_HOME >
// ~/.local/share/career-agent. It never reads working-directory files.
func ResolveDataRoot(explicit string) (string, error) {
	for _, candidate := range []string{
		strings.TrimSpace(explicit),
		strings.TrimSpace(os.Getenv(DataRootEnv)),
	} {
		if candidate != "" {
			return filepath.Abs(candidate)
		}
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "career-agent"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for data root: %w", err)
	}
	return filepath.Join(home, ".local", "share", "career-agent"), nil
}

func ValidateApplicantID(id string) error {
	if !applicantIDRe.MatchString(id) {
		return fmt.Errorf("invalid applicant id %q: must match %s", id, applicantIDRe.String())
	}
	return nil
}

func PathsFor(dataRoot, applicantID string) (ApplicantPaths, error) {
	if err := ValidateApplicantID(applicantID); err != nil {
		return ApplicantPaths{}, err
	}
	absRoot, err := filepath.Abs(dataRoot)
	if err != nil {
		return ApplicantPaths{}, fmt.Errorf("resolve data root: %w", err)
	}
	root := filepath.Join(absRoot, "applicants", applicantID)
	return ApplicantPaths{
		DataRoot:     absRoot,
		ApplicantID:  applicantID,
		Root:         root,
		ConfigPath:   filepath.Join(root, "config.yaml"),
		DBPath:       filepath.Join(root, "applications.db"),
		ArtifactsDir: filepath.Join(root, "artifacts"),
		StagingDir:   filepath.Join(root, "staging"),
		ApprovalsDir: filepath.Join(root, "approvals"),
		BrowserDir:   filepath.Join(root, "browser-profile"),
		CacheDir:     filepath.Join(root, "cache"),
		LogsDir:      filepath.Join(root, "logs"),
		BackupsDir:   filepath.Join(root, "backups"),
		SecretsPath:  filepath.Join(root, "secrets.env"),
		LockPath:     filepath.Join(root, "session.lock"),
	}, nil
}

// EnsureLayout creates every isolated applicant directory with 0700 perms and
// rejects symbolic links at the root boundary.
func EnsureLayout(p ApplicantPaths) error {
	security.SetPrivateUmask()
	dirs := []string{
		p.DataRoot,
		filepath.Join(p.DataRoot, "applicants"),
		p.Root,
		p.ArtifactsDir,
		p.StagingDir,
		p.ApprovalsDir,
		p.BrowserDir,
		p.CacheDir,
		p.LogsDir,
		p.BackupsDir,
	}
	for _, dir := range dirs {
		if info, err := os.Lstat(dir); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing symbolic link directory %q", dir)
			}
			if !info.IsDir() {
				return fmt.Errorf("expected directory at %q", dir)
			}
			if err := os.Chmod(dir, security.PrivateDirMode); err != nil {
				return fmt.Errorf("secure directory %q: %w", dir, err)
			}
			continue
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect directory %q: %w", dir, err)
		}
		if err := os.MkdirAll(dir, security.PrivateDirMode); err != nil {
			return fmt.Errorf("create directory %q: %w", dir, err)
		}
	}
	return nil
}

// SessionLock enforces single-process ownership over an applicant's state.
type SessionLock struct {
	file *os.File
}

func AcquireSessionLock(p ApplicantPaths) (*SessionLock, error) {
	if err := EnsureLayout(p); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p.LockPath, os.O_CREATE|os.O_RDWR, security.PrivateFileMode)
	if err != nil {
		return nil, fmt.Errorf("open session lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("applicant %q is already locked by another active session", p.ApplicantID)
		}
		return nil, fmt.Errorf("lock applicant %q: %w", p.ApplicantID, err)
	}
	return &SessionLock{file: f}, nil
}

func (l *SessionLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}
