package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

var outputDirFlag string

func downloadParent() (string, error) {
	parent := outputDirFlag
	if parent == "" {
		parent = os.Getenv("LIVE48_OUTPUT_DIR")
	}
	if parent == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		parent = filepath.Join(home, "Downloads")
	}
	// FFmpeg resolves relative concat inputs against the list file's directory.
	parent, err := filepath.Abs(parent)
	if err != nil {
		return "", err
	}
	if volume := macVolume(parent); volume != "" {
		if err := checkMount(volume); err != nil {
			return "", err
		}
	}
	return parent, nil
}

func macVolume(path string) string {
	if runtime.GOOS == "darwin" && strings.HasPrefix(path, "/Volumes/") {
		name, _, _ := strings.Cut(strings.TrimPrefix(path, "/Volumes/"), "/")
		return filepath.Join("/Volumes", name)
	}
	return ""
}

func checkMount(volume string) error {
	dir, err := os.Lstat(volume)
	if err != nil {
		return fmt.Errorf("output volume unavailable: %w", err)
	}
	parent, err := os.Stat(filepath.Dir(volume))
	if err != nil {
		return err
	}
	if !dir.IsDir() || dir.Sys().(*syscall.Stat_t).Dev == parent.Sys().(*syscall.Stat_t).Dev {
		return fmt.Errorf("output volume is not mounted: %s", volume)
	}
	return nil
}

func createDownloadDir(dir string) error {
	if volume := macVolume(dir); volume != "" {
		// Never create a mount point, even if the drive disappeared during fetch.
		root, err := os.OpenRoot(volume)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := checkMount(volume); err != nil {
			return err
		}
		return root.MkdirAll(strings.TrimPrefix(dir, volume+"/"), 0755)
	}
	return os.MkdirAll(dir, 0755)
}

func newDownloadDir(parent string, info liveInfo, liveID string, testMode bool) (string, error) {
	if info.startTime.IsZero() || info.startTime.UnixMilli() <= 0 {
		return "", fmt.Errorf("missing replay start time for live %s", liveID)
	}
	china, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return "", err
	}
	start := info.startTime.In(china)
	name := sanitizePathName(info.userName)
	if name == "" {
		name = "unknown"
	}
	base := fmt.Sprintf("%s-%s-%s", name, start.Format("060102-1504"), liveID)
	if testMode {
		base += "-test"
	}
	return filepath.Join(parent, start.Format("2006-01"), base), nil
}

var (
	monthName   = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)
	archiveName = regexp.MustCompile(`(?s)^.+-[0-9]{6}-[0-9]{4}-([0-9]+)(-test)?$`)
)

// Search only the configured parent, its month directories and its old archive.
// ReadDir keeps paths literal and surfaces permission failures that Glob hides.
func lookupDownload(parent, id string, testMode bool) (string, error) {
	if id == "" || strings.Trim(id, "0123456789") != "" {
		return "", fmt.Errorf("invalid live ID")
	}
	var found string
	dirs := []string{parent}
	for i := 0; i < len(dirs); i++ {
		dir := dirs[i]
		entries, err := os.ReadDir(dir)
		if i == 0 && os.IsNotExist(err) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			name := entry.Name()
			if i == 0 && (name == "old" || monthName.MatchString(name)) {
				if entry.IsDir() {
					dirs = append(dirs, filepath.Join(dir, name))
				} else if entry.Type()&os.ModeSymlink != 0 {
					return "", fmt.Errorf("refusing linked archive directory: %s", filepath.Join(dir, name))
				}
				continue
			}
			m := archiveName.FindStringSubmatch(name)
			if m == nil || m[1] != id || (m[2] != "") != testMode {
				continue
			}
			path := filepath.Join(dir, name)
			if !entry.IsDir() {
				return "", fmt.Errorf("expected a download directory: %s", path)
			}
			if found != "" {
				// Explicit video backfills leave the original audio archive in old.
				// Prefer the completed monthly video, but fail on other ambiguities.
				switch {
				case filepath.Dir(found) == filepath.Join(parent, "old") && completedMonthlyVideo(parent, path, id):
					found = path
					continue
				case filepath.Dir(path) == filepath.Join(parent, "old") && completedMonthlyVideo(parent, found, id):
					continue
				default:
					return "", fmt.Errorf("multiple downloads found for liveid %s: %s, %s", id, found, path)
				}
			}
			found = path
		}
	}
	return found, nil
}

func archiveFile(dir, ext string) string {
	return filepath.Join(dir, filepath.Base(dir)+ext)
}

func completedMonthlyVideo(parent, dir, id string) bool {
	month := filepath.Dir(dir)
	if filepath.Dir(month) != parent || !monthName.MatchString(filepath.Base(month)) {
		return false
	}
	for _, ext := range []string{".m4a", ".mp4", ".m4a.complete"} {
		info, err := os.Lstat(archiveFile(dir, ext))
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return false
		}
	}
	data, err := os.ReadFile(archiveFile(dir, ".m4a.complete"))
	return err == nil && strings.TrimSpace(string(data)) == id
}
