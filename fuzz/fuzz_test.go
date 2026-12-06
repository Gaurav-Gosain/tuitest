package fuzz_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Gaurav-Gosain/tuitest"
	"github.com/Gaurav-Gosain/tuitest/fuzz"
	"github.com/Gaurav-Gosain/tuitest/tape"
)

// buggyBin is the fixture TUI with deliberate bugs, built once for the package.
var buggyBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tuitest-fuzz-fixture-")
	if err != nil {
		panic(err)
	}
	buggyBin = filepath.Join(dir, "buggytui")
	build := exec.Command("go", "build", "-o", buggyBin, "../testdata/buggytui")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		panic("building buggytui fixture: " + err.Error())
	}
	code := m.Run()
	// Remove the build directory whatever the outcome, so a failing run does
	// not leave binaries behind.
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// argvFor returns the fixture command line for one deliberate bug.
func argvFor(bug string) []string {
	return []string{buggyBin, "-bug", bug}
}

// baseOptions are shared by the end-to-end tests: small, bounded, and quiet, so
// the suite stays fast and cannot run away.
func baseOptions(t *testing.T, bug string) fuzz.Options {
	t.Helper()
	return fuzz.Options{
		Argv:       argvFor(bug),
		Iterations: 20,
		Gen: fuzz.Config{
			Cols:          80,
			Rows:          24,
			ActionsPerRun: 40,
		},
		Limits: fuzz.Limits{
			// Well under the default, to keep the suite quick. The fixture
			// either answers immediately or never.
			HangAfter: 1500 * time.Millisecond,
		},
		StopOnFirst:   true,
		Shrink:        true,
		ShrinkBudget:  120,
		SettleTimeout: 750 * time.Millisecond,
		// Corpus is left empty so no test writes outside its temp dir unless it
		// sets one explicitly.
	}
}

// acknowledged makes every settle in the session wait for the fixture to catch
// up with its input, instead of for its output to go quiet.
//
// A quiet window is a guess about the program's speed. On a loaded machine the
// fixture can go unscheduled for longer than the window, the settle returns on
// the screen from before the last key was handled, and a session that sent the
// triggering key finds nothing, or a shrink candidate that still triggers the
// bug is judged not to, or the confirmation replay misses. Each of those failed
// the finding tests intermittently under load. With -ack the fixture records
// how much input it has handled and how much output it has written for it, and
// the session waits until the input count matches Terminal.InputBytes, that
// much output has reached the emulator, and the frame was drawn at the current
// size. None of that depends on how fast the machine is.
//
// The fixture must answer every input event for this to hold, so it is not for
// hang-on-narrow, which wedges and never acknowledges again. SettleTimeout is
// raised because it now bounds a wait on the program's state rather than a
// guess: it is only reached if the fixture never catches up, and a starved
// fixture catches up eventually.
func acknowledged(t *testing.T, opts fuzz.Options) fuzz.Options {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ack")
	opts.Argv = append(append([]string(nil), opts.Argv...), "-ack", path)
	opts.SettleTimeout = 15 * time.Second
	opts.CaughtUp = func(term *tuitest.Terminal) bool {
		body, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		var pid, cols, rows int
		var in, out int64
		if _, err := fmt.Sscanf(string(body), "%d %d %d %d %d", &pid, &in, &out, &cols, &rows); err != nil {
			return false
		}
		// An acknowledgement left by an earlier run of the fixture says
		// nothing about this one.
		if pid != term.Pid() {
			return false
		}
		if in != term.InputBytes() {
			return false
		}
		if got, _ := term.Progress(); got < out {
			return false
		}
		c, r := term.Screen().Size()
		return c == cols && r == rows
	}
	return opts
}

// runFuzz runs a session under a deadline derived from the test's own, so a
// wedged fixture can never hang the suite.
func runFuzz(t *testing.T, opts fuzz.Options) *fuzz.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	res, err := fuzz.Run(ctx, opts)
	if err != nil {
		t.Fatalf("fuzz.Run: %v", err)
	}
	return res
}

func findFailure(res *fuzz.Result, kind fuzz.FailureKind) *fuzz.Failure {
	for _, f := range res.Failures {
		if f.Kind == kind {
			return f
		}
	}
	return nil
}

func summarise(res *fuzz.Result) string {
	if len(res.Failures) == 0 {
		return "no failures"
	}
	var b strings.Builder
	for _, f := range res.Failures {
		b.WriteString(string(f.Kind) + ": " + f.Detail + "\n")
	}
	return b.String()
}

// The control. A well-behaved program must produce no findings at all, across
// several seeds. This is the test that guards against the detectors becoming
// noise, and it is the one that caught two real false positives during
// development: an idle program being reported as hung, and silence accumulated
// while nothing was being sent counting toward the hang bound.
//
// Verified to fail on broken code: dropping the minIgnoredInputs gate from
// checkHang makes seeds report spurious hangs here.
func TestWellBehavedProgramProducesNoFindings(t *testing.T) {
	t.Parallel()

	for _, seed := range []uint64{1, 2, 3, 7} {
		t.Run("seed"+strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			opts := acknowledged(t, baseOptions(t, "none"))
			opts.Seed = seed
			opts.Iterations = 8
			opts.StopOnFirst = false

			res := runFuzz(t, opts)
			if len(res.Failures) != 0 {
				t.Fatalf("the well-behaved fixture must produce no findings, got:\n%s", summarise(res))
			}
		})
	}
}

// A program without mouse support never enables mouse reporting, so a real
// terminal never sends it a mouse report, and it is right to ignore the ones
// the fuzzer sends anyway. The hang detector used to count every one of them as
// input the program failed to answer, and a run that ended on a drag (a press,
// up to six moves and a release) handed it enough unanswered input to call a
// healthy idle program hung.
func TestProgramWithoutMouseSupportIsNotHung(t *testing.T) {
	t.Parallel()

	for _, seed := range []uint64{1, 2, 3, 7, 11, 13} {
		t.Run("seed"+strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			opts := acknowledged(t, baseOptions(t, "none"))
			opts.Argv = append(opts.Argv, "-no-mouse")
			opts.Seed = seed
			opts.Iterations = 8
			opts.StopOnFirst = false
			opts.Shrink = false

			res := runFuzz(t, opts)
			if f := findFailure(res, fuzz.FailHang); f != nil {
				t.Fatalf("a program that ignores mouse reports it never asked for was reported hung: %s\n%s",
					f.Detail, tape.Sprint(f.Commands[max(0, len(f.Commands)-10):]))
			}
		})
	}
}

// Verified to fail on broken code: making ExitStatus.Crashed always return
// false makes the fuzzer miss the panic entirely and this test fails.
func TestFindsPanicAndMinimisesToTheTriggeringKey(t *testing.T) {
	t.Parallel()

	opts := acknowledged(t, baseOptions(t, "panic-on-key"))
	opts.Seed = 1
	// The bug is bound to one key out of a large space, so this needs enough
	// iterations to be sure of sending it.
	opts.Iterations = 40

	res := runFuzz(t, opts)

	f := findFailure(res, fuzz.FailCrash)
	if f == nil {
		t.Fatalf("expected a crash finding, got:\n%s", summarise(res))
	}

	// The reproduction must be minimal and must contain the key that causes it.
	if !containsKey(f.Commands, "F5") {
		t.Fatalf("the reproduction must contain the key that triggers the panic (%s):\n%s\nscreen:\n%s",
			f.Detail, tape.Sprint(f.Commands), f.Screen)
	}
	if len(f.Commands) > 6 {
		t.Fatalf("reproduction is %d commands, expected minimisation to a handful (%s):\n%s",
			len(f.Commands), f.Detail, tape.Sprint(f.Commands))
	}
	if !f.Verified {
		t.Error("the minimised reproduction did not reproduce on confirmation")
	}
	if f.Original <= len(f.Commands) {
		t.Errorf("Original=%d and minimised=%d: minimisation should have reduced the input",
			f.Original, len(f.Commands))
	}
}

// Verified to fail on broken code: making TermState.Dirty always return false
// makes the fuzzer miss the unrestored terminal and this test fails.
func TestFindsTerminalLeftInABadState(t *testing.T) {
	t.Parallel()

	opts := acknowledged(t, baseOptions(t, "dirty-exit"))
	opts.Seed = 5
	opts.Iterations = 30

	res := runFuzz(t, opts)

	f := findFailure(res, fuzz.FailDirtyExit)
	if f == nil {
		t.Fatalf("expected a dirty-terminal finding, got:\n%s", summarise(res))
	}
	// The fixture leaves all three of these set, and the message is what tells
	// an author what to fix.
	for _, want := range []string{"alternate screen", "mouse tracking", "cursor still hidden"} {
		if !strings.Contains(f.Detail, want) {
			t.Errorf("detail should mention %q, got %q", want, f.Detail)
		}
	}
	if !f.Verified {
		t.Error("the minimised reproduction did not reproduce on confirmation")
	}
}

// Verified to fail on broken code: removing the Resize handling from
// monitor.noteCommand, or making checkHang return nil unconditionally, makes
// the fuzzer miss the wedge and this test fails.
func TestFindsHangAndMinimisesToTheTriggeringResize(t *testing.T) {
	t.Parallel()

	opts := baseOptions(t, "hang-on-narrow")
	opts.Seed = 3
	opts.Iterations = 12

	res := runFuzz(t, opts)

	f := findFailure(res, fuzz.FailHang)
	if f == nil {
		t.Fatalf("expected a hang finding, got:\n%s", summarise(res))
	}
	// The wedge only happens at a single column, so a correct reproduction must
	// resize to one.
	if !containsNarrowResize(f.Commands) {
		t.Fatalf("the reproduction must contain the resize that wedges the program:\n%s",
			tape.Sprint(f.Commands))
	}
	if len(f.Commands) > 12 {
		t.Fatalf("reproduction is %d commands, expected minimisation:\n%s",
			len(f.Commands), tape.Sprint(f.Commands))
	}
}

// A reproduction is only useful if it is a tape the parser accepts, so the
// generated text must survive a round trip.
//
// Verified to fail on broken code: making Quote return its argument unquoted
// makes the emitted Raw lines unparseable and this test fails.
func TestReproductionTapeParsesBack(t *testing.T) {
	t.Parallel()

	opts := acknowledged(t, baseOptions(t, "panic-on-key"))
	opts.Seed = 1
	opts.Iterations = 40

	res := runFuzz(t, opts)
	f := findFailure(res, fuzz.FailCrash)
	if f == nil {
		t.Fatalf("expected a crash finding, got:\n%s", summarise(res))
	}

	text := fuzz.TapeFor(f)
	parsed, err := tape.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatalf("the generated reproduction does not parse: %v\n%s", err, text)
	}
	// The file is the reproduction plus a trailing assertion, so it parses to
	// more commands than were minimised, and the reproduction must be a prefix
	// of it.
	if len(parsed) <= len(f.Commands) {
		t.Fatalf("reproduction parsed to %d commands, want more than the %d minimised (the assertion is missing):\n%s",
			len(parsed), len(f.Commands), text)
	}
	for i := range f.Commands {
		if parsed[i].Kind != f.Commands[i].Kind {
			t.Fatalf("command %d is %v, want %v; the reproduction is not a prefix of the file:\n%s",
				i, parsed[i].Kind, f.Commands[i].Kind, text)
		}
	}
	// A crash reproduction has to assert something, or running it reports a
	// pass while the program still crashes.
	if last := parsed[len(parsed)-1]; last.Kind != tape.KindExpectExit {
		t.Errorf("a crash reproduction must end in an assertion, ends in %v:\n%s", last.Kind, text)
	}
	// The header must carry the information needed to act on the finding.
	for _, want := range []string{"crash", "seed", "replay with"} {
		if !strings.Contains(text, want) {
			t.Errorf("reproduction header should mention %q:\n%s", want, text)
		}
	}
}

// The corpus turns findings into regression tests: a case written on one run
// must be replayed and still reported on the next.
//
// Verified to fail on broken code: making replayCorpus return nil without
// reading the directory makes this test fail, because the known case is never
// re-reported.
func TestCorpusIsWrittenAndReplayedAsARegression(t *testing.T) {
	t.Parallel()

	// t.TempDir is removed automatically, so nothing is written outside it.
	corpus := t.TempDir()

	opts := acknowledged(t, baseOptions(t, "dirty-exit"))
	opts.Seed = 5
	opts.Iterations = 30
	opts.Corpus = corpus

	first := runFuzz(t, opts)
	if findFailure(first, fuzz.FailDirtyExit) == nil {
		t.Fatalf("expected a dirty-terminal finding on the first run, got:\n%s", summarise(first))
	}

	entries, err := os.ReadDir(corpus)
	if err != nil {
		t.Fatal(err)
	}
	var tapes []string
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tape" {
			tapes = append(tapes, e.Name())
		}
	}
	if len(tapes) == 0 {
		t.Fatalf("no reproduction was written to the corpus directory")
	}

	// Replay only: no new generation, so anything reported must have come from
	// the corpus entry written above.
	replay := opts
	replay.Iterations = 0
	replay.Duration = time.Nanosecond
	replay.Shrink = false

	second := runFuzz(t, replay)
	replayed := findFailure(second, fuzz.FailDirtyExit)
	if replayed == nil {
		t.Fatalf("the corpus entry should still reproduce on replay, got:\n%s", summarise(second))
	}

	// A replayed finding was not generated from a seed in this session, so it
	// must say which entry it came from and must not offer a seed to rerun
	// with. It used to carry Seed 0 and Iteration 0, and the report told the
	// reader to rerun with --seed 0.
	if replayed.CorpusEntry != tapes[0] {
		t.Errorf("CorpusEntry = %q, want %q", replayed.CorpusEntry, tapes[0])
	}
	if tape := fuzz.TapeFor(replayed); strings.Contains(tape, "--seed") {
		t.Errorf("a replayed finding offers a seed to rerun with:\n%s", tape)
	}
}

// A session must be reproducible from its seed, or none of the reported seeds
// are actionable.
//
// Verified to fail on broken code: seeding the generator from the clock instead
// of the run seed makes the two sessions diverge and this test fails.
func TestSameSeedProducesTheSameSession(t *testing.T) {
	t.Parallel()

	// One set of options for both sessions: the fixture's argv carries the
	// acknowledgement file, and two paths would make the Spawn lines differ.
	opts := acknowledged(t, baseOptions(t, "panic-on-key"))
	opts.Seed = 99
	opts.Iterations = 40
	run := func() string {
		res := runFuzz(t, opts)
		f := findFailure(res, fuzz.FailCrash)
		if f == nil {
			return "none"
		}
		return tape.Sprint(f.Commands)
	}

	a, b := run(), run()
	if a != b {
		t.Fatalf("the same seed produced different reproductions:\n--- first ---\n%s\n--- second ---\n%s", a, b)
	}
	if a == "none" {
		t.Fatal("expected the session to find the planted crash")
	}
}

// The reproduction header and the CLI tell a reader that --seed with the
// failure's seed and --iterations 1 regenerates the failing input. This holds
// that claim to the code: a finding from a later iteration must come back, with
// the same unminimised input, as iteration 0 of a one-iteration session.
func TestReportedSeedRegeneratesTheFailingIteration(t *testing.T) {
	t.Parallel()

	opts := acknowledged(t, baseOptions(t, "panic-on-key"))
	opts.Seed = 1
	opts.Iterations = 40
	opts.Shrink = false
	first := findFailure(runFuzz(t, opts), fuzz.FailCrash)
	if first == nil {
		t.Fatal("expected the session to find the planted crash")
	}
	if first.Iteration == 0 {
		t.Fatal("the crash was found at iteration 0, where the session and iteration seeds coincide; pick a seed that finds it later")
	}
	// Nothing was minimised, so nothing may claim it was. Original used to be
	// the generated length and Commands the prefix run before the failure, so
	// a session with shrinking off reported "minimised 72 commands to 68".
	if tape := fuzz.TapeFor(first); strings.Contains(tape, "# minimised from") {
		t.Errorf("a session with shrinking off claims a minimisation:\n%s", tape)
	}

	// The same options with only the seed and the count changed. The fixture's
	// argv carries the acknowledgement file, and a second path would make the
	// Spawn lines of the two runs differ.
	again := opts
	again.Seed = first.Seed
	again.Iterations = 1
	second := findFailure(runFuzz(t, again), fuzz.FailCrash)
	if second == nil {
		t.Fatalf("rerunning with the reported seed %d found nothing", first.Seed)
	}
	// The seed promises the generated input, so that is what is compared: its
	// length, and the text of every command both runs sent. The number of
	// commands sent before the crash was seen is not compared. The program
	// panics while later input is still being written, and how many of those
	// writes land first depends on the scheduler. Comparing Original failed
	// one CI run under -race with 62 commands against 61.
	if second.Iteration != 0 || second.Generated != first.Generated {
		t.Fatalf("rerun found iteration %d with %d generated commands, want iteration 0 with %d",
			second.Iteration, second.Generated, first.Generated)
	}
	if first.Generated < len(first.Commands) || second.Generated < len(second.Commands) {
		t.Fatalf("a finding sent more commands than were generated: %d of %d, and %d of %d",
			len(first.Commands), first.Generated, len(second.Commands), second.Generated)
	}
	n := min(len(first.Commands), len(second.Commands))
	if a, b := tape.Sprint(first.Commands[:n]), tape.Sprint(second.Commands[:n]); a != b {
		t.Fatalf("rerunning with the reported seed sent different commands:\n--- first ---\n%s\n--- rerun ---\n%s", a, b)
	}
}

func containsKey(cmds []tape.Command, want string) bool {
	for _, c := range cmds {
		if c.Kind != tape.KindKey {
			continue
		}
		for _, k := range c.Keys {
			if k == want {
				return true
			}
		}
	}
	return false
}

func containsNarrowResize(cmds []tape.Command) bool {
	for _, c := range cmds {
		if c.Kind == tape.KindResize && c.Cols <= 1 {
			return true
		}
	}
	return false
}

// countLiveFixtures reports how many copies of the fixture binary are running.
// It reads /proc directly rather than shelling out to pgrep, so it does not
// depend on tools being installed and cannot itself spawn anything.
func countLiveFixtures(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Skipf("no /proc on this platform: %v", err)
	}
	n := 0
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue // not a pid directory
		}
		target, err := os.Readlink(filepath.Join("/proc", e.Name(), "exe"))
		if err != nil {
			continue // gone, or not ours to inspect
		}
		if target == buggyBin {
			n++
		}
	}
	return n
}

// A fuzz session spawns one program per iteration plus one per shrink replay,
// which is hundreds of processes. Every one of them must be reaped. A harness
// that leaks them fills the machine, and this project has been bitten by that
// before, so it is asserted rather than assumed.
//
// Verified to fail on broken code: removing the `defer p.Close()` from drive
// leaves dozens of fixture processes alive and this test fails.
func TestSessionLeavesNoProcessesBehind(t *testing.T) {
	// Deliberately not parallel: it counts processes globally, so a concurrent
	// test spawning the same fixture would make the count meaningless.
	before := countLiveFixtures(t)

	opts := baseOptions(t, "hang-on-narrow")
	opts.Seed = 3
	opts.Iterations = 6
	runFuzz(t, opts)

	// Teardown signals the process group and waits for it, but the kernel may
	// take a moment to clear the /proc entry of a reaped process.
	deadline := time.Now().Add(10 * time.Second)
	var after int
	for time.Now().Before(deadline) {
		after = countLiveFixtures(t)
		if after <= before {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%d fixture processes were still running after the session (was %d before); "+
		"a fuzz run must reap every program it spawns", after, before)
}

// A program that cannot be started must be reported as an error, not as a
// clean run. Silently succeeding here would let a typo in the command line
// look like a program with no bugs, which is the most misleading possible
// outcome for a tool whose entire job is finding bugs.
//
// Verified to fail on broken code: swallowing the spawn error in
// driveReportingSpawn and returning (nil, nil) makes Run report success and
// this test fails.
func TestUnstartableProgramIsAnError(t *testing.T) {
	t.Parallel()

	opts := baseOptions(t, "none")
	opts.Argv = []string{filepath.Join(t.TempDir(), "does-not-exist")}
	opts.Iterations = 3

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	res, err := fuzz.Run(ctx, opts)
	if err == nil {
		t.Fatalf("a program that cannot be started must be an error, got result: %+v", res)
	}
	if !strings.Contains(err.Error(), "cannot start") {
		t.Errorf("the error should say the program could not be started, got %q", err)
	}
}

// TestCrashReproductionIsARealRegressionTest covers both halves of what a saved
// crash has to be, from one fuzzing session, because each session spawns real
// programs and the package is already the slowest one here.
//
// Running the file must report the failure. Before the assertion was appended,
// a reproduction replayed the input, exited 0, and read as a passing test while
// the program still crashed, which is worse than no file at all.
//
// Replaying it from the corpus must not run that assertion. The fuzzer
// re-drives a saved entry to check a fix, and an ExpectExit would wait for an
// exit that a fixed program never makes, turning every fixed entry into a
// false hang.
//
// Verified to fail on broken code: making assertionFor return "" for FailCrash
// fails the first half, and removing the marker truncation in parseTapeFile
// fails the second.
func TestCrashReproductionIsARealRegressionTest(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := acknowledged(t, baseOptions(t, "panic-on-key"))
	opts.Seed = 1
	opts.Iterations = 40
	opts.Corpus = dir

	res := runFuzz(t, opts)
	f := findFailure(res, fuzz.FailCrash)
	if f == nil {
		t.Fatalf("expected a crash finding, got:\n%s", summarise(res))
	}

	text := fuzz.TapeFor(f)
	whole, err := tape.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatalf("the generated reproduction does not parse: %v\n%s", err, text)
	}
	if last := whole[len(whole)-1]; last.Kind != tape.KindExpectExit {
		t.Fatalf("a crash reproduction must end in an assertion, ends in %v:\n%s", last.Kind, text)
	}
	if err := tape.NewPlayer().Run(whole); err == nil {
		t.Errorf("running the crash reproduction reported a pass:\n%s", text)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no corpus entry written: %v", err)
	}
	replayed, err := fuzz.LoadCorpusEntry(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("loading the corpus entry: %v", err)
	}
	if len(replayed) >= len(whole) {
		t.Errorf("corpus replay kept the assertion: %d commands replayed, %d in the file",
			len(replayed), len(whole))
	}
	for _, c := range replayed {
		if c.Kind == tape.KindExpectExit {
			t.Fatalf("corpus replay would run the assertion, changing the reproduction")
		}
	}
}
