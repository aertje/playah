package radio

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Event kinds that the player sends to the user interface.
const (
	EventProperty = "property"
	EventError    = "error"
	EventExit     = "exit"

	// EventRestart tells that mpv ended by itself and that the player
	// started a new mpv. The new mpv plays nothing yet: App.Handle loads
	// the stream again.
	EventRestart = "restart"
)

// meterLabel names the level filter in the mpv audio chain.
const meterLabel = "lvl"

// prebufferSeconds is how much sound mpv must hold before it starts to
// play. mpv holds the stream paused until the cache reaches this amount,
// so a slow start does not break up the first seconds of the sound.
const prebufferSeconds = 2

// MeterProperty is the mpv property that holds the level of each audio
// channel. The astats filter fills it about 16 times each second.
const MeterProperty = "af-metadata/" + meterLabel

// meterFilter measures the peak level and the RMS level of each channel.
// The measure options keep the message small, because mpv sends the full
// property value on each change.
const meterFilter = "@" + meterLabel + ":lavfi=[astats=metadata=1:reset=1:" +
	"measure_perchannel=Peak_level+RMS_level:measure_overall=none]"

// Event is one message from mpv.
type Event struct {
	Kind string // EventProperty, EventError, EventExit or EventRestart
	Name string // property name, for EventProperty
	Data any    // property value, for EventProperty
	Text string // message, for EventError, EventExit and EventRestart

	// Stream names the stream that the event belongs to, by the number
	// that Player.Load gave it. A property event and the end of a failed
	// stream carry the stream that mpv was on when it sent them. The error
	// reply to a command carries the latest stream. App.Handle drops a
	// stream event that is not from the latest stream.
	Stream int64
}

// Player runs an mpv process and talks to it over the JSON IPC socket.
//
// When mpv ends by itself, for example because its audio output went away
// while the computer slept, the player starts a new mpv and sends
// EventRestart. It gives up after maxRestarts restarts within
// restartWindow, and sends EventExit.
type Player struct {
	Events chan Event

	// done closes first when Close starts. It frees a reader that waits
	// to deliver an event while nobody reads Events.
	done chan struct{}

	// stream counts the loadfile commands that the player sent. Load
	// moves it, and App reads it from the goroutine of the screen. It
	// keeps counting across a restart, so an event of the old mpv cannot
	// pass for the stream that the new mpv plays.
	stream atomic.Int64

	mu     sync.Mutex
	nextID int64
	closed bool

	// cmd, conn and exited belong to the current mpv process, and a
	// restart replaces all three. exited closes when that process ends.
	// Only waitLoop calls cmd.Wait, because two calls at the same time
	// are a data race.
	cmd    *exec.Cmd
	conn   net.Conn
	exited chan struct{}

	// gone holds the reason that no mpv takes commands, while the player
	// waits to restart it or after it gave up. A command then fails with
	// this message instead of a raw socket error.
	gone error

	// broke tells that the reader killed the current mpv, because the
	// connection broke while mpv still ran.
	broke bool

	// volume is the volume that a new mpv starts with.
	volume int

	// restarts holds the times of the recent restarts.
	restarts []time.Time

	// reported tells that the user interface heard of the end of mpv.
	// The reader and the waiter both see that end, and one message is
	// enough.
	reported bool

	// quietID is the request id of a command whose error the user must
	// not see. The level filter uses it, because it is optional.
	quietID int64

	// loads maps the request id of each loadfile command that waits for
	// its reply to the stream number of that command.
	loads map[int64]int64
}

// properties lists the mpv properties that the user interface shows.
// mpv sends the current value as soon as it accepts the observe command.
var properties = []string{
	"pause",
	"core-idle",
	"idle-active",
	"metadata",
	"media-title",
	"audio-bitrate",
	"audio-codec-name",
	"audio-params/samplerate",
	"audio-params/channels",
	"demuxer-cache-duration",
	"volume",
	MeterProperty,
}

const (
	// eventBuffer is the room of the Events channel.
	eventBuffer = 64

	// writeTimeout bounds one write to mpv. A write that stalls would
	// hold the lock of the player, and Close would wait for it.
	writeTimeout = 2 * time.Second

	// maxLine is the longest line from mpv that the reader keeps. A longer
	// line is skipped, because one odd message must not end the reader.
	maxLine = 1024 * 1024

	// brokenGrace is how long the reader waits for the exit of mpv before
	// it calls a read error a broken connection. A dead mpv closes the
	// socket first, and waitLoop then names the true cause.
	brokenGrace = time.Second

	// maxRestarts is how many times the player starts mpv again within
	// restartWindow. An mpv that keeps dying would otherwise restart
	// forever.
	maxRestarts   = 3
	restartWindow = time.Minute

	// restartDelay is the pause before a restart. After the computer
	// wakes, the audio server may need a moment before it takes a new
	// client.
	restartDelay = time.Second
)

// brokenText is the message for a read error while mpv still runs.
const brokenText = "lost the connection to mpv, please restart"

// brokenCause names the end of an mpv that the reader killed, because
// the connection broke while mpv still ran.
const brokenCause = "the connection to mpv broke"

// errNoMpv is the fault of a command that met an mpv which had just ended.
// The exit event follows at once, and its message names the cause.
var errNoMpv = errors.New("mpv is not running")

// StartPlayer starts mpv in idle mode and connects to it.
func StartPlayer(volume int) (*Player, error) {
	if _, err := exec.LookPath("mpv"); err != nil {
		return nil, errors.New("mpv is not on the PATH, please install mpv first")
	}

	p := newPlayer(nil, eventBuffer)
	p.volume = volume
	if err := p.spawn(); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

// mpvArgs returns the command line of mpv.
//
// mpv writes its warnings and errors to its output, which the player sends
// to the log file. The quiet option drops the status line, and mpv reads
// no keys from the terminal.
func mpvArgs(volume int) []string {
	return []string{
		"--idle=yes",
		"--no-video",
		"--quiet",
		"--no-input-terminal",
		"--msg-level=all=warn",
		"--pause=no",
		"--cache=yes",
		"--cache-pause-initial=yes",
		fmt.Sprintf("--cache-pause-wait=%d", prebufferSeconds),
		// The first extra file is file descriptor 3 in the child.
		"--input-ipc-client=fd://3",
		fmt.Sprintf("--volume=%d", volume),
	}
}

// spawn starts one mpv process and makes it the current one.
//
// mpv gets one end of a socket pair as its IPC channel, so no socket file
// exists for another process to find. mpv quits when that channel closes,
// which also happens when playah dies without a chance to clean up.
func (p *Player) spawn() error {
	conn, child, err := socketPair()
	if err != nil {
		return fmt.Errorf("the IPC channel to mpv did not open: %w", err)
	}

	p.mu.Lock()
	volume := p.volume
	p.mu.Unlock()

	cmd := exec.Command("mpv", mpvArgs(volume)...)
	cmd.ExtraFiles = []*os.File{child}
	// The log is optional: mpv plays without it.
	logFile, _ := openMpvLog()
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	err = cmd.Start()
	// The child holds its own copies now. Without this close, mpv would
	// never see the end of the channel when playah dies.
	_ = child.Close()
	if logFile != nil {
		_ = logFile.Close()
	}
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("mpv did not start: %w", err)
	}

	exited := make(chan struct{})
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = conn.Close()
		return errors.New("the player is closed")
	}
	p.cmd, p.conn, p.exited = cmd, conn, exited
	p.gone = nil
	p.broke = false
	p.reported = false
	p.quietID = 0
	p.loads = nil
	p.mu.Unlock()

	go p.readLoop()
	go p.waitLoop(cmd, conn, exited)

	for i, name := range properties {
		if err := p.command("observe_property", i+1, name); err != nil {
			return err
		}
	}

	// The level filter is optional. An mpv build without the astats
	// filter rejects the command, and playah then shows no meter. The
	// player hides that fault, because the sound plays without the
	// filter. A command line option cannot do this: a filter that fails
	// there stops the audio.
	_ = p.writeCommand(true, "af", "add", meterFilter)

	return nil
}

// socketPair makes a connected pair of unix sockets. The first is the
// connection of the player, and the second goes to mpv.
func socketPair() (net.Conn, *os.File, error) {
	// The lock keeps a process that another goroutine starts from
	// inheriting the descriptors before they are marked close-on-exec.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}

	mine := os.NewFile(uintptr(fds[0]), "mpv-ipc-player")
	child := os.NewFile(uintptr(fds[1]), "mpv-ipc-mpv")
	// FileConn duplicates the descriptor, so the file closes after it.
	conn, err := net.FileConn(mine)
	_ = mine.Close()
	if err != nil {
		_ = child.Close()
		return nil, nil, err
	}
	return conn, child, nil
}

// newPlayer makes a player around a connection to mpv. It starts no
// process and no goroutine.
func newPlayer(conn net.Conn, buffer int) *Player {
	return &Player{
		conn:   conn,
		Events: make(chan Event, buffer),
		done:   make(chan struct{}),
	}
}

// Load starts a new stream and replaces the current one. Each Load that
// reaches mpv gives the stream the next number, which Stream reports.
func (p *Player) Load(url string) error {
	if err := p.command("set_property", "pause", false); err != nil {
		return err
	}
	return p.write(false, true, "loadfile", url, "replace")
}

// Stream returns the number of the latest stream that Load sent to mpv.
// It stays zero until the first Load.
func (p *Player) Stream() int64 { return p.stream.Load() }

// Stop ends playback and returns mpv to the idle state.
func (p *Player) Stop() error { return p.command("stop") }

// TogglePause switches between play and pause.
func (p *Player) TogglePause() error { return p.command("cycle", "pause") }

// SetPause pauses or resumes the sound.
func (p *Player) SetPause(paused bool) error {
	return p.command("set_property", "pause", paused)
}

// SetVolume sets the mpv volume in percent. A restarted mpv starts with
// the last volume that mpv took.
func (p *Player) SetVolume(v int) error {
	if err := p.command("set_property", "volume", v); err != nil {
		return err
	}
	p.mu.Lock()
	p.volume = v
	p.mu.Unlock()
	return nil
}

// Close shuts mpv down and releases the connection. It is safe to call
// more than once.
func (p *Player) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	if p.done != nil {
		close(p.done)
	}
	cmd, conn, exited := p.cmd, p.conn, p.exited
	p.mu.Unlock()

	_ = p.writeCommand(false, "quit")
	if cmd != nil && exited != nil {
		select {
		case <-exited:
		case <-time.After(2 * time.Second):
			// mpv ignored the quit command.
			_ = cmd.Process.Kill()
			select {
			case <-exited:
			case <-time.After(2 * time.Second):
			}
		}
	}
	if conn != nil {
		_ = conn.Close()
	}
}

// command sends one mpv command and drops the reply, except for errors.
func (p *Player) command(args ...any) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("the player is closed")
	}
	p.mu.Unlock()
	return p.writeCommand(false, args...)
}

// writeCommand sends one mpv command. A quiet command keeps its error
// reply away from the user interface.
func (p *Player) writeCommand(quiet bool, args ...any) error {
	return p.write(quiet, false, args...)
}

// write sends one mpv command. A load command also takes the next stream
// number, and the reader maps the reply back to it.
func (p *Player) write(quiet, load bool, args ...any) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	// A player without a connection cannot send a command. The user
	// interface shows the message, and the process continues.
	if p.gone != nil {
		return p.gone
	}
	if p.conn == nil {
		return errors.New("the player has no connection to mpv")
	}
	select {
	case <-p.exited:
		// The waiter sets gone in a moment.
		return errNoMpv
	default:
	}

	id := p.nextID + 1
	payload, err := json.Marshal(map[string]any{
		"command":    args,
		"request_id": id,
	})
	if err != nil {
		return err
	}

	p.nextID = id
	if quiet {
		p.quietID = id
	}
	if load {
		if p.loads == nil {
			p.loads = make(map[int64]int64)
		}
		p.loads[id] = p.stream.Add(1)
	}

	_ = p.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := p.conn.Write(append(payload, '\n')); err != nil {
		if load {
			// The command did not go out, so the stream does not exist.
			delete(p.loads, id)
			p.stream.Add(-1)
		}
		// A socket that the other end closed means that mpv ended, and
		// the exit event names the cause. A raw "broken pipe" helps no
		// one.
		if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) ||
			errors.Is(err, net.ErrClosed) {
			return errNoMpv
		}
		return err
	}
	return nil
}

// ipcMessage covers both the event messages and the command replies.
type ipcMessage struct {
	Event   string          `json:"event"`
	ID      int64           `json:"request_id"`
	Name    string          `json:"name"`
	Data    json.RawMessage `json:"data"`
	Reason  string          `json:"reason"`
	Error   string          `json:"error"`
	EntryID int64           `json:"playlist_entry_id"` // start-file
}

// errLineTooLong marks a line that readLine skipped.
var errLineTooLong = errors.New("the line from mpv is too long")

// readLine reads one line without its newline. A line longer than maxLine
// comes back as errLineTooLong after the reader has consumed all of it.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	tooLong := false
	for {
		chunk, more, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if !tooLong {
			if len(line)+len(chunk) > maxLine {
				tooLong = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		if more {
			continue
		}
		if tooLong {
			return nil, errLineTooLong
		}
		return line, nil
	}
}

// streamTracker follows which stream mpv is on. mpv answers a loadfile
// command at once, and it sends start-file when the stream really starts.
// The reply therefore tells the number of the stream that starts next.
type streamTracker struct {
	current int64           // the stream that mpv is on
	pending int64           // the stream of the last accepted loadfile
	entries map[int64]int64 // playlist entry id to stream number
}

// accepted notes the reply to a loadfile command. A reply that holds the
// playlist entry id lets start-file name its stream exactly, even when
// two loads came in quick succession.
func (t *streamTracker) accepted(stream, entry int64) {
	t.pending = stream
	if entry == 0 {
		return
	}
	if t.entries == nil {
		t.entries = make(map[int64]int64)
	}
	t.entries[entry] = stream
}

// started adopts the stream that begins now.
func (t *streamTracker) started(entry int64) {
	stream, ok := t.entries[entry]
	switch {
	case ok && entry != 0:
		delete(t.entries, entry)
		// An older load that never started is gone for good.
		for id, s := range t.entries {
			if s < stream {
				delete(t.entries, id)
			}
		}
	case t.pending != 0:
		stream = t.pending
	default:
		return
	}
	t.current = stream
	if t.pending == stream {
		t.pending = 0
	}
}

// failed drops the stream of a rejected loadfile, so a start-file that
// follows does not take its number.
func (t *streamTracker) failed(stream int64) {
	if t.pending == stream {
		t.pending = 0
	}
}

// readLoop reads the newline delimited JSON that mpv sends.
//
// Each mpv process gets its own reader, which reads the connection that was
// current when it started. A restart starts a new reader, and the stream
// tracker starts afresh with it.
func (p *Player) readLoop() {
	p.mu.Lock()
	cmd, conn, exited := p.cmd, p.conn, p.exited
	p.mu.Unlock()

	reader := bufio.NewReaderSize(conn, 64*1024)
	var tracker streamTracker

	for {
		line, err := readLine(reader)
		if errors.Is(err, errLineTooLong) {
			continue
		}
		if err != nil {
			p.readFailed(cmd, exited)
			return
		}

		var msg ipcMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}

		switch {
		case msg.Event == "property-change":
			var value any
			if len(msg.Data) > 0 {
				_ = json.Unmarshal(msg.Data, &value)
			}
			p.send(Event{Kind: EventProperty, Name: msg.Name, Data: value, Stream: tracker.current})

		case msg.Event == "start-file":
			tracker.started(msg.EntryID)

		case msg.Event == "end-file" && msg.Reason == "error":
			p.send(Event{Kind: EventError, Text: "the stream failed, check the URL", Stream: tracker.current})

		case msg.Event == "":
			p.reply(&tracker, msg)
		}
	}
}

// reply handles the answer to one command.
func (p *Player) reply(tracker *streamTracker, msg ipcMessage) {
	stream, isLoad := p.takeLoad(msg.ID)
	failed := msg.Error != "" && msg.Error != "success"

	if isLoad {
		if failed {
			tracker.failed(stream)
		} else {
			var result struct {
				Entry int64 `json:"playlist_entry_id"`
			}
			_ = json.Unmarshal(msg.Data, &result)
			tracker.accepted(stream, result.Entry)
		}
	}
	if !failed || p.isQuiet(msg.ID) {
		return
	}

	// A rejected load belongs to its own stream. Any other command
	// belongs to the latest one.
	if !isLoad {
		stream = p.Stream()
	}
	p.send(Event{Kind: EventError, Text: "mpv: " + msg.Error, Stream: stream})
}

// readFailed handles a read error of the reader of one mpv process. A read
// error after Close is the normal end of the reader.
func (p *Player) readFailed(cmd *exec.Cmd, exited <-chan struct{}) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return
	}

	// A dead mpv closes the socket before the waiter sees the exit, and
	// the exit message names the cause better than a broken connection.
	if exited != nil {
		select {
		case <-exited:
			return
		case <-time.After(brokenGrace):
		case <-p.done:
			return
		}
	}

	// mpv still runs, but nothing can reach it. The reader kills it, and
	// the waiter then starts a new one.
	if cmd != nil {
		p.mu.Lock()
		if p.cmd == cmd {
			p.broke = true
		}
		p.mu.Unlock()
		_ = cmd.Process.Kill()
		return
	}
	if p.markReported() {
		p.send(Event{Kind: EventError, Text: brokenText, Stream: p.Stream()})
	}
}

// markReported reports whether the caller is the first to tell the user
// that mpv is gone.
func (p *Player) markReported() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reported {
		return false
	}
	p.reported = true
	return true
}

// waitLoop reaps one mpv process, and it starts a new one when the
// process ended by itself. It is the only caller of cmd.Wait.
func (p *Player) waitLoop(cmd *exec.Cmd, conn net.Conn, exited chan struct{}) {
	err := cmd.Wait()
	close(exited)
	// The connection of a dead mpv is no use, and the close frees the
	// reader of this process.
	_ = conn.Close()

	p.mu.Lock()
	closed := p.closed
	cause := exitCause(cmd.ProcessState, err)
	if p.broke && p.cmd == cmd {
		cause = brokenCause
	}
	p.mu.Unlock()
	if closed {
		return
	}

	appendMpvLog("playah: mpv ended: " + cause)
	p.recover()
}

// The messages of a restart. They stay short for the screen: the log
// names the cause.
const (
	restartedText     = "mpv restarted"
	restartingText    = "mpv is restarting"
	keepsStoppingText = "mpv keeps stopping, please restart"
	noRestartText     = "mpv could not start again, please restart"
)

// recover starts a new mpv after the current one ended, unless mpv ended
// too often of late. The cause goes to the log by the caller.
func (p *Player) recover() {
	if !p.allowRestart(time.Now()) {
		p.giveUp(errors.New(keepsStoppingText))
		return
	}

	p.setGone(errors.New(restartingText))
	select {
	case <-time.After(restartDelay):
	case <-p.done:
		return
	}

	if err := p.spawn(); err != nil {
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return
		}
		appendMpvLog("playah: mpv did not restart: " + err.Error())
		p.giveUp(errors.New(noRestartText))
		return
	}
	p.send(Event{Kind: EventRestart, Text: restartedText})
}

// allowRestart notes one restart at the given time, and it reports whether
// the restart stays within the limit.
func (p *Player) allowRestart(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	recent := p.restarts[:0]
	for _, t := range p.restarts {
		if now.Sub(t) < restartWindow {
			recent = append(recent, t)
		}
	}
	p.restarts = recent
	if len(p.restarts) >= maxRestarts {
		return false
	}
	p.restarts = append(p.restarts, now)
	return true
}

// setGone makes each command fail with the given message.
func (p *Player) setGone(err error) {
	p.mu.Lock()
	p.gone = err
	p.mu.Unlock()
}

// giveUp tells the user interface that mpv is gone for good.
func (p *Player) giveUp(err error) {
	p.setGone(err)
	if p.markReported() {
		p.send(Event{Kind: EventExit, Text: err.Error()})
	}
}

// exitCause describes how a process ended, such as "exit code 2" or
// "signal: broken pipe".
func exitCause(state *os.ProcessState, err error) string {
	if state == nil {
		if err != nil {
			return err.Error()
		}
		return "unknown cause"
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return "signal: " + ws.Signal().String()
	}
	return fmt.Sprintf("exit code %d", state.ExitCode())
}

// takeLoad returns the stream of a loadfile request, and it forgets the
// request.
func (p *Player) takeLoad(id int64) (int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stream, ok := p.loads[id]
	delete(p.loads, id)
	return stream, ok
}

// isQuiet reports whether the reader must drop the error of a reply.
func (p *Player) isQuiet(id int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return id != 0 && id == p.quietID
}

// send delivers an event. It waits for room in the channel, because a
// lost pause or exit event would leave the screen wrong for good, and it
// gives up when Close starts. The level meter is the exception: a newer
// level follows within a fraction of a second, so a full channel drops it
// instead of holding the reader.
func (p *Player) send(e Event) {
	if e.Kind == EventProperty && e.Name == MeterProperty {
		select {
		case p.Events <- e:
		default:
		}
		return
	}
	select {
	case p.Events <- e:
	case <-p.done:
	}
}
