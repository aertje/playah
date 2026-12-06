package radio

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// mpvLogName is the file that takes the output of the current mpv. The
// file of the mpv before it keeps the same name with ".1" added, so the
// log of an mpv that died survives the restart.
const mpvLogName = "mpv.log"

// logDir returns the directory for the log files of this user.
//
// On macOS this is ~/Library/Logs/playah. On Linux it is
// $XDG_STATE_HOME/playah, which is ~/.local/state/playah by default.
func logDir() (string, error) {
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Logs", appName), nil
	}

	// The XDG spec says to ignore a relative path.
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, appName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", appName), nil
}

// mpvLogPath returns the path of the log file of the current mpv.
func mpvLogPath() (string, error) {
	dir, err := logDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, mpvLogName), nil
}

// openMpvLog keeps the last log as the old one, and it opens an empty log
// for a new mpv. Each start empties the log, so it cannot grow without end.
func openMpvLog() (*os.File, error) {
	path, err := mpvLogPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), dirPerms); err != nil {
		return nil, err
	}
	if err := os.Rename(path, path+".1"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, configPerms)
}

// appendMpvLog adds one line of playah to the log of the current mpv. The
// log is optional, so a fault is dropped.
func appendMpvLog(line string) {
	path, err := mpvLogPath()
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, configPerms)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
}
