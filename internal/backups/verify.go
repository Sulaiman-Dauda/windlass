package backups

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/dbdetect"
	"github.com/windlass-dev/windlass/internal/store/db"
)

// A verified backup is one whose database dump was loaded into a throwaway
// copy of the database and counted. The copy runs the live container's own
// image and environment with no network and no mounts, so it touches
// nothing of the project's, and it is removed when the check ends. The
// check runs before the archive is written, while the dump is still plain.

// Values of backups.verify_status. Empty means no check was asked for.
const (
	verifyOK      = "verified"
	verifyBad     = "unverified"
	verifyNotRun  = "not_run"
	verifyNothing = "nothing"
)

// Values of backup_schedules.verify.
const (
	VerifyOff    = "off"
	VerifyWeekly = "weekly"
	VerifyEvery  = "every"
)

// VerifyMemorySetting is the settings key for the memory, in MiB, the
// throwaway database may use. DefaultVerifyMemoryMB applies when it is
// unset or not a number from MinVerifyMemoryMB to MaxVerifyMemoryMB. An
// empty MySQL 8.4 holds about 450 MiB and was killed loading a small dump
// at 512, so the default leaves it room.
const (
	VerifyMemorySetting   = "backups_verify_memory_mb"
	DefaultVerifyMemoryMB = 1024
	MinVerifyMemoryMB     = 128
	MaxVerifyMemoryMB     = 65536
)

const (
	// verifyHeadroom is the memory the host must keep free beyond the
	// throwaway's own limit, so the check cannot starve the live services.
	verifyHeadroom = 256 << 20
	// verifyDiskFactor times the dump's size, plus verifyDiskHeadroom, is
	// the disk Docker must have free for the throwaway's data directory: a
	// loaded database with its indexes outgrows its dump.
	verifyDiskFactor   = 2
	verifyDiskHeadroom = 1 << 30
	// verifyTimeout bounds the whole check, load included.
	verifyTimeout = time.Hour
	// maxCommandOutput caps what a listing or count command may print.
	maxCommandOutput = 8 << 20
	// trailerWindow is how much of the dump's end is kept to find its
	// completion line, which is followed by a few blank or SET lines.
	trailerWindow = 4096
	// maxVerifyDetail caps the stored reason.
	maxVerifyDetail = 500
)

// verifySlot lets one dump check run at a time on the server, so two
// cannot both pass the free memory and disk checks and then use twice the
// room.
var verifySlot = make(chan struct{}, 1)

// Variables so tests need not wait.
var (
	// verifyReadyTimeout bounds the throwaway's first start; a MySQL image
	// initialises its data directory first, which is the slow part.
	verifyReadyTimeout = 5 * time.Minute
	verifyPoll         = 2 * time.Second
)

// verifyResult is what one check found, for the backup's row.
type verifyResult struct {
	status, detail string
	tables, rows   int64
	ran            bool
}

// VerifyMemoryMB returns the throwaway database's memory limit in MiB.
func (s *Service) VerifyMemoryMB(ctx context.Context) int {
	raw, err := s.q.GetSetting(ctx, VerifyMemorySetting)
	if err != nil {
		return DefaultVerifyMemoryMB
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < MinVerifyMemoryMB || n > MaxVerifyMemoryMB {
		return DefaultVerifyMemoryMB
	}
	return n
}

// SetVerifyMemoryMB sets the throwaway database's memory limit in MiB.
func (s *Service) SetVerifyMemoryMB(ctx context.Context, mb int) error {
	if mb < MinVerifyMemoryMB || mb > MaxVerifyMemoryMB {
		return fmt.Errorf("the memory limit must be from %d to %d MiB", MinVerifyMemoryMB, MaxVerifyMemoryMB)
	}
	return s.q.SetSetting(ctx, db.SetSettingParams{Key: VerifyMemorySetting, Value: strconv.Itoa(mb)})
}

// CheckVerify reports whether v is a schedule's verify value.
func CheckVerify(v string) error {
	switch v {
	case VerifyOff, VerifyWeekly, VerifyEvery:
		return nil
	}
	return errNoVerify
}

// verifyDump loads the backup's dump into a throwaway copy of the database
// and counts it. It never fails the backup: what it found goes on the row.
func (s *Service) verifyDump(ctx context.Context, project string, dump dumpResult) verifyResult {
	nothing := func(detail string) verifyResult {
		return verifyResult{status: verifyNothing, detail: detail}
	}
	switch dump.status {
	case dumpNone:
		return nothing("no database in this project to check")
	case dumpFailed:
		return nothing("the dump failed, so there was nothing to check")
	case dumpIncluded:
	default:
		return nothing("no database dump to check")
	}
	load, counts, tables := dbdetect.LoadCommands[dump.engine], dbdetect.CountCommands[dump.engine], dbdetect.TableCommands[dump.engine]
	ready, trailer := dbdetect.ReadyCommands[dump.engine], dbdetect.DumpTrailers[dump.engine]
	if load == "" || counts == "" || tables == "" || ready == "" || trailer == "" {
		return nothing(fmt.Sprintf("Windlass cannot check %s dumps yet", dump.engine))
	}
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	res := s.verify(ctx, project, dump, load, counts, tables, ready, trailer)
	// Whatever step was running when ctx ended failed for that reason, so
	// the reason is that it stopped, not the step's error.
	if res.status == verifyNotRun && ctx.Err() != nil {
		res = stoppedResult(ctx)
	}
	res.detail = clip(res.detail, maxVerifyDetail)
	if res.status != verifyOK {
		s.logger.Warn("backup dump not verified", "project", project, "status", res.status, "reason", res.detail)
	}
	return res
}

// stoppedResult is the reason when ctx ended: the check's hour ran out, or
// the backup was stopped.
func stoppedResult(ctx context.Context) verifyResult {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return verifyResult{status: verifyNotRun, detail: fmt.Sprintf("the check took longer than %s", verifyTimeout)}
	}
	return verifyResult{status: verifyNotRun, detail: "the check stopped before it finished"}
}

func (s *Service) verify(ctx context.Context, project string, dump dumpResult, load, counts, tables, ready, trailer string) verifyResult {
	notRun := func(format string, args ...any) verifyResult {
		return verifyResult{status: verifyNotRun, detail: fmt.Sprintf(format, args...)}
	}
	bad := func(format string, args ...any) verifyResult {
		return verifyResult{status: verifyBad, detail: fmt.Sprintf(format, args...), ran: true}
	}
	stopped := func() verifyResult { return stoppedResult(ctx) }

	// The live tables are read first, just after the dump, from the
	// catalog alone: no table is scanned on the live database.
	out, err := s.runCommand(ctx, dump.container, tables, nil)
	if err != nil {
		return notRun("could not list the live database's tables: %s", errorLine(err))
	}
	live := parseTables(out)

	select {
	case verifySlot <- struct{}{}:
		defer func() { <-verifySlot }()
	case <-ctx.Done():
		return notRun("another backup's check was still running when this one had to stop")
	}

	// The throwaway's data directory is an anonymous volume under Docker's
	// root, often the live database's disk, so a load that fills it would
	// stop the live database writing.
	// A reading that fails stops the check: it is not worth the live
	// database's disk or memory.
	free, err := s.agent.Docker().FreeSpace(ctx)
	if err != nil {
		return notRun("could not read the free disk where Docker keeps its data, so the check did not run")
	}
	need := verifyDiskFactor*dump.size + verifyDiskHeadroom
	if int64(min(free, math.MaxInt64)) < need {
		return notRun("the check needs about %s of free disk where Docker keeps its data and there is %s; free some disk",
			mib(need), mib(int64(min(free, math.MaxInt64))))
	}

	limitMB := s.VerifyMemoryMB(ctx)
	limit := int64(limitMB) << 20
	m, err := s.agent.Host().Metrics(ctx)
	// No used memory, or none free, is a reading that went wrong (a
	// /proc/meminfo with no MemAvailable, or one above MemTotal), not a
	// running server.
	if err != nil || m.MemoryTotal == 0 || m.MemoryUsed == 0 || m.MemoryUsed >= m.MemoryTotal {
		return notRun("could not read the server's free memory, so the check did not run")
	}
	var freeMem int64
	if m.MemoryTotal > m.MemoryUsed {
		freeMem = int64(min(m.MemoryTotal-m.MemoryUsed, math.MaxInt64))
	}
	if freeMem < limit+verifyHeadroom {
		return notRun("the check needs %s of free memory and the server has %s; lower the limit in Settings or free memory",
			mib(limit+verifyHeadroom), mib(freeMem))
	}

	id, err := s.agent.Docker().StartScratch(ctx, dump.container, limit)
	if err != nil {
		return notRun("could not start a throwaway copy of the database: %s", firstLine(err))
	}
	defer func() {
		if err := s.agent.Docker().RemoveScratch(context.WithoutCancel(ctx), id); err != nil {
			s.logger.Warn("remove the throwaway database", "project", project, "container", id, "error", err)
		}
	}()
	if err := s.waitReady(ctx, id, ready); err != nil {
		if ctx.Err() != nil {
			return stopped()
		}
		return notRun("the throwaway copy of the database did not start: %s", err)
	}

	end, readErr, err := s.loadDump(ctx, id, load, dump.path)
	if readErr != nil {
		if ctx.Err() != nil {
			return stopped()
		}
		return notRun("could not read the spooled dump: %s", firstLine(readErr))
	}
	if !bytes.Contains(end, []byte(trailer)) {
		if ctx.Err() != nil {
			return stopped()
		}
		return bad("the dump ends without the line its tool writes last, so it was cut short")
	}
	if err != nil {
		if ctx.Err() != nil {
			return stopped()
		}
		// A database killed for memory drops the client's connection; that
		// says nothing about the dump.
		if lostServer(err) || !s.answers(ctx, id, ready) {
			return notRun("the throwaway database stopped during the load, most likely out of its %d MiB of memory; raise the limit in Settings, Backups", limitMB)
		}
		return bad("the dump did not load into a fresh database: %s", errorLine(err))
	}

	out, err = s.runCommand(ctx, id, counts, nil)
	if err != nil {
		return notRun("the dump loaded, but its rows could not be counted: %s", errorLine(err))
	}
	restored := parseCounts(out)
	var missing []string
	for _, t := range live {
		if _, ok := restored[t]; !ok {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		more := ""
		if len(missing) > 3 {
			more = fmt.Sprintf(" and %d more", len(missing)-3)
			missing = missing[:3]
		}
		return bad("the live database has tables the dump does not: %s%s", strings.Join(missing, ", "), more)
	}
	var rows int64
	for _, n := range restored {
		rows += n
	}
	return verifyResult{status: verifyOK, tables: int64(len(restored)), rows: rows, ran: true,
		detail: fmt.Sprintf("%s, %s", plural(int64(len(restored)), "table"), plural(rows, "row"))}
}

// waitReady polls the throwaway database until it answers.
func (s *Service) waitReady(ctx context.Context, id, ready string) error {
	deadline := time.Now().Add(verifyReadyTimeout)
	for {
		if _, err := s.runCommand(ctx, id, ready, nil); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("it did not answer within %s", verifyReadyTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(verifyPoll):
		}
	}
}

// answers reports whether the throwaway database still answers.
func (s *Service) answers(ctx context.Context, id, ready string) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := s.runCommand(ctx, id, ready, nil)
	return err == nil
}

// lostServerErrors are the clients' words for a server that went away
// mid-load, as when the kernel kills it for memory.
var lostServerErrors = []string{
	"Lost connection to MySQL server",
	"MySQL server has gone away",
	"Lost connection to server",
	"Server has gone away",
	"server closed the connection unexpectedly",
	"terminating connection because of crash of another server process",
	"the database system is in recovery mode",
	"connection to server was lost",
}

func lostServer(err error) bool {
	msg := err.Error()
	for _, s := range lostServerErrors {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// loadDump streams the spooled dump into the load command and returns the
// dump's last bytes, read whether or not the load took them all. readErr is
// a failure to read the spool, which says nothing about the dump; loadErr
// is the load command's.
func (s *Service) loadDump(ctx context.Context, id, load, spool string) (end []byte, readErr, loadErr error) {
	f, err := s.agent.FS().OpenArchive(ctx, spool)
	if err != nil {
		return nil, err, nil
	}
	defer f.Close()
	tail := &tailBuffer{max: trailerWindow}
	src := &readRecorder{r: f}
	_, loadErr = s.runCommand(ctx, id, load, io.TeeReader(src, tail))
	// A load that stopped early leaves the rest unread; the trailer check
	// needs the end, so it is read through.
	if _, err := io.Copy(tail, src); err != nil && src.err == nil {
		src.err = err
	}
	return tail.bytes(), src.err, loadErr
}

// readRecorder keeps the first error, other than the end of the file, that
// reading r returned.
type readRecorder struct {
	r   io.Reader
	err error
}

func (rr *readRecorder) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if err != nil && err != io.EOF && rr.err == nil {
		rr.err = err
	}
	return n, err
}

// runCommand runs a shell command in a container, feeding it in when not
// nil, and returns its output. A non-zero exit is an error carrying the
// command's own message.
func (s *Service) runCommand(ctx context.Context, id, command string, in io.Reader) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sess, err := s.agent.Exec().Start(ctx, agent.ExecReq{
		ContainerID: id, Cmd: []string{"sh", "-c", command}, Stdin: in != nil,
	})
	if err != nil {
		return "", err
	}
	defer sess.Close()
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		for chunk := range sess.Output() {
			if out.Len()+len(chunk) <= maxCommandOutput {
				out.Write(chunk)
			}
		}
	}()
	var writeErr error
	if in != nil {
		buf := make([]byte, 256<<10)
		for {
			n, rerr := in.Read(buf)
			if n > 0 {
				if err := sess.Write(buf[:n]); err != nil {
					writeErr = err
					break
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				writeErr = rerr
				break
			}
		}
		if err := sess.CloseWrite(); err != nil && writeErr == nil {
			writeErr = err
		}
	}
	code, waitErr := sess.Wait()
	<-done
	switch {
	case waitErr != nil:
		return out.String(), waitErr
	case code != 0:
		return out.String(), fmt.Errorf("exit code %d", code)
	case writeErr != nil:
		return out.String(), writeErr
	}
	return out.String(), nil
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append(t.buf[:0:0], t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) bytes() []byte { return t.buf }

// parseTables reads one table name per line.
func parseTables(out string) []string {
	var names []string
	for line := range strings.Lines(out) {
		if name, _, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "\t"); name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// parseCounts reads "schema.table<TAB>rows" lines. A count that does not
// parse counts as zero rows; the table is still there.
func parseCounts(out string) map[string]int64 {
	counts := map[string]int64{}
	for line := range strings.Lines(out) {
		name, n, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "\t")
		if name == "" {
			continue
		}
		v, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		counts[name] = v
	}
	return counts
}

// errorStart matches the start of the line a database client gives its
// error on: Postgres's ERROR and FATAL, MySQL's ERROR 1064, and psql's own
// "psql: error:" before it reaches a server. Ahead of the mark there may be
// the exec's "exit status N: " and psql's "psql:<stdin>:12: ". The mark must
// start the line: a DETAIL line's row can hold the word ERROR too.
var errorStart = regexp.MustCompile(`^(?:exit status \d+: )?(?:psql:(?:[^:\s]*:\d+:)? )?(ERROR|FATAL|error:)`)

// errorLine is the client's error line from err, from its mark on, with
// anything quoted blanked. Other lines of a database's output, such as a
// DETAIL line, can hold row values, so with no error line the reason is a
// fixed text rather than any line of it.
func errorLine(err error) string {
	for line := range strings.Lines(strings.TrimSpace(err.Error())) {
		if m := errorStart.FindStringSubmatchIndex(line); m != nil {
			return blankQuoted(strings.TrimSpace(line[m[2]:]))
		}
	}
	return "it failed without saying why"
}

// firstLine is the first line of an error that is not a database's own
// output, such as a file read or a Docker call, so it holds no row values.
func firstLine(err error) string {
	line, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	return line
}

// blankQuoted replaces whatever is in quotes with an ellipsis, from the
// first quote to the last quote of the same kind, so a value holding that
// quote, as O'Brien does, is blanked whole. A quote left open ends the line.
func blankQuoted(s string) string {
	var b strings.Builder
	for {
		i := strings.IndexAny(s, `'"`)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		q := s[i]
		b.WriteString(s[:i+1])
		b.WriteString("…")
		j := strings.LastIndexByte(s, q)
		if j == i {
			return b.String()
		}
		b.WriteByte(q)
		s = s[j+1:]
	}
}

// mib formats bytes as whole MiB.
func mib(n int64) string {
	if n < 0 {
		n = 0
	}
	return fmt.Sprintf("%d MiB", n>>20)
}

// plural formats n with thousands separators and the noun.
func plural(n int64, noun string) string {
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if n != 1 {
		noun += "s"
	}
	return b.String() + " " + noun
}

// errNoVerify is returned for a verify value a schedule cannot hold.
var errNoVerify = errors.New("verify must be off, weekly or every")
