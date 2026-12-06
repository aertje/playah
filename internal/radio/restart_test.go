package radio

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// useTempLogDir points the log directory of this test at a temporary
// directory, so a test that starts mpv writes no real log file.
func useTempLogDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	path, err := mpvLogPath()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, dir) {
		t.Fatalf("the test would write to the real log path %s", path)
	}
	return path
}

// TestLogDirFollowsXDG checks the log path on Linux, with and without
// XDG_STATE_HOME. The spec says to ignore a relative path.
func TestLogDirFollowsXDG(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS keeps logs in ~/Library/Logs")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	cases := map[string]string{
		"/var/state":     "/var/state/playah",
		"relative/state": filepath.Join(home, ".local", "state", "playah"),
		"":               filepath.Join(home, ".local", "state", "playah"),
	}
	for env, want := range cases {
		t.Setenv("XDG_STATE_HOME", env)
		got, err := logDir()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("XDG_STATE_HOME=%q: log dir = %s, want %s", env, got, want)
		}
	}
}

// TestMpvLogKeepsTheLastOne opens the log twice. The second open keeps
// the first log as the old one, so the log of a dead mpv survives the
// restart, and it starts the new log empty.
func TestMpvLogKeepsTheLastOne(t *testing.T) {
	path := useTempLogDir(t)

	f, err := openMpvLog()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("first mpv\n")
	_ = f.Close()
	appendMpvLog("playah: mpv ended: signal: killed")

	f, err = openMpvLog()
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	old, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if want := "first mpv\nplayah: mpv ended: signal: killed\n"; string(old) != want {
		t.Errorf("old log = %q, want %q", old, want)
	}
	if cur, err := os.ReadFile(path); err != nil || len(cur) != 0 {
		t.Errorf("new log = %q, %v, want an empty file", cur, err)
	}
}

// TestExitCauseNamesTheCodeOrTheSignal runs processes that end in both
// ways.
func TestExitCauseNamesTheCodeOrTheSignal(t *testing.T) {
	cases := map[string]string{
		"exit 3":        "exit code 3",
		"kill -PIPE $$": "signal: broken pipe",
	}
	for script, want := range cases {
		cmd := exec.Command("sh", "-c", script)
		err := cmd.Run()
		if got := exitCause(cmd.ProcessState, err); got != want {
			t.Errorf("%q: cause = %q, want %q", script, got, want)
		}
	}
}

// TestRestartsAreLimited allows maxRestarts restarts within the window,
// refuses the next, and allows one again once the window moved on.
func TestRestartsAreLimited(t *testing.T) {
	p := newPlayer(nil, 1)
	start := time.Now()
	for i := range maxRestarts {
		if !p.allowRestart(start.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("restart %d was refused", i+1)
		}
	}
	if p.allowRestart(start.Add(maxRestarts * time.Second)) {
		t.Fatal("a restart over the limit was allowed")
	}
	if !p.allowRestart(start.Add(restartWindow + time.Second)) {
		t.Error("a restart after the window was refused")
	}
}

// TestCommandAfterTheEndOfMpvNamesTheCause checks that a command to a dead
// mpv never shows a raw socket error such as "broken pipe".
func TestCommandAfterTheEndOfMpvNamesTheCause(t *testing.T) {
	p, f := newFake(t, 16)
	_ = f.conn.Close()

	// The first write may still fit in the socket buffer, so a few tries
	// are needed before the closed end shows.
	var err error
	for range 10 {
		if err = p.SetVolume(50); err != nil {
			break
		}
	}
	if !errors.Is(err, errNoMpv) {
		t.Errorf("command error = %v, want %v", err, errNoMpv)
	}

	exited := make(chan struct{})
	close(exited)
	p.mu.Lock()
	p.exited = exited
	p.mu.Unlock()
	if err := p.TogglePause(); !errors.Is(err, errNoMpv) {
		t.Errorf("command error after the exit = %v, want %v", err, errNoMpv)
	}

	gone := errors.New(keepsStoppingText)
	p.giveUp(gone)
	if ev := event(t, p); ev.Kind != EventExit || ev.Text != gone.Error() {
		t.Errorf("event = %+v, want the exit with its cause", ev)
	}
	if err := p.TogglePause(); !errors.Is(err, gone) {
		t.Errorf("command error after giving up = %v, want %v", err, gone)
	}
}

// TestRestartLoadsTheStreamAgain checks that the app plays the stream
// again on a new mpv, and that a paused stream comes back paused.
func TestRestartLoadsTheStreamAgain(t *testing.T) {
	for _, paused := range []bool{false, true} {
		p, f := newFake(t, 16)
		a := NewApp(p, Config{Volume: 80}, "")
		a.State.URL = "https://example.com/stream"
		a.State.Loaded = true
		a.State.Paused = paused
		a.State.Err = "mpv is not running"

		a.Handle(Event{Kind: EventRestart, Text: restartedText})
		if a.State.Err != "" || a.State.Notice != restartedText {
			t.Errorf("paused=%v: err=%q notice=%q, want no error and the restart notice",
				paused, a.State.Err, a.State.Notice)
		}

		f.load()
		if paused {
			req := f.next()
			if len(req.Command) != 3 || req.Command[1] != "pause" || req.Command[2] != true {
				t.Errorf("command after the load = %v, want pause on", req.Command)
			}
		}
	}
}

// TestRestartWithoutAStreamLoadsNothing checks that an idle player stays
// idle after a restart.
func TestRestartWithoutAStreamLoadsNothing(t *testing.T) {
	p, f := newFake(t, 16)
	a := NewApp(p, Config{Volume: 80}, "")
	a.Handle(Event{Kind: EventRestart, Text: "restarted"})
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	if req := f.next(); req.Command[0] != "stop" {
		t.Errorf("first command = %v, want only the stop of the test", req.Command)
	}
}

// TestKilledMpvIsRestarted kills a real mpv. The player must start a new
// one that takes commands, at the volume that the old one had, and the log
// must name the cause. The test needs mpv but no network.
func TestKilledMpvIsRestarted(t *testing.T) {
	if _, err := exec.LookPath("mpv"); err != nil {
		t.Skip("mpv is not installed")
	}
	logPath := useTempLogDir(t)

	p, err := StartPlayer(0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.SetVolume(42); err != nil {
		t.Fatal(err)
	}

	p.mu.Lock()
	old := p.cmd
	p.mu.Unlock()
	if err := old.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(guard)
	for restarted := false; !restarted; {
		select {
		case ev := <-p.Events:
			switch ev.Kind {
			case EventRestart:
				if ev.Text != restartedText {
					t.Errorf("restart text = %q, want %q", ev.Text, restartedText)
				}
				restarted = true
			case EventExit:
				t.Fatalf("the player gave up: %s", ev.Text)
			}
		case <-deadline:
			t.Fatal("mpv was not restarted")
		}
	}

	p.mu.Lock()
	cur := p.cmd
	p.mu.Unlock()
	if cur == old {
		t.Fatal("the player kept the dead mpv")
	}
	if !strings.Contains(strings.Join(cur.Args, " "), "--volume=42") {
		t.Errorf("new mpv args = %v, want the last volume", cur.Args)
	}
	if err := p.SetVolume(50); err != nil {
		t.Errorf("the new mpv takes no command: %v", err)
	}

	oldLog, err := os.ReadFile(logPath + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(oldLog), "playah: mpv ended: signal: killed") {
		t.Errorf("old log = %q, want the cause", oldLog)
	}
}
