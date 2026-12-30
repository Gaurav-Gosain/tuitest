package tuitest

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

// orderMirror records each chunk and what the screen showed when the chunk
// reached it.
type orderMirror struct {
	term *Terminal
	mu   sync.Mutex
	buf  bytes.Buffer
	seen []string
}

func (m *orderMirror) Write(p []byte) (int, error) {
	// Snapshot takes the terminal's lock, so a mirror written under that
	// lock hangs here and the test times out.
	screen := m.term.Snapshot()
	m.mu.Lock()
	m.buf.Write(p)
	m.seen = append(m.seen, screen)
	m.mu.Unlock()
	return len(p), nil
}

func (m *orderMirror) bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.buf.Bytes()...)
}

// TestOutputMirrorGetsAChunkBeforeTheScreen pins the order in onData: the
// output mirror gets a chunk before the screen shows it. Before the fix the
// screen was woken first, so a test that waited for text and then read the
// mirror could find the text on screen and not yet in the mirror.
//
// The check is made inside the mirror's Write: at that moment the screen
// must not show the chunk yet. That holds or fails on every run, whatever
// the scheduler does.
func TestOutputMirrorGetsAChunkBeforeTheScreen(t *testing.T) {
	m := &orderMirror{}
	term := newTerminal(config{cols: 20, rows: 5, outMirror: m})
	m.term = term

	term.onData([]byte("first"))
	term.onData([]byte("\r\nsecond"))

	if len(m.seen) != 2 {
		t.Fatalf("the mirror got %d chunks, want 2", len(m.seen))
	}
	if strings.Contains(m.seen[0], "first") {
		t.Errorf("the screen showed the first chunk before the mirror got it:\n%s", m.seen[0])
	}
	if strings.Contains(m.seen[1], "second") || !strings.Contains(m.seen[1], "first") {
		t.Errorf("when the mirror got the second chunk the screen showed:\n%s", m.seen[1])
	}
	if got := string(m.bytes()); got != "first\r\nsecond" {
		t.Errorf("the mirror holds %q", got)
	}
}
