package ops

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/skir-hz/ghosthand/internal/events"
)

// The first heartbeat of a sudo command comes after sudoFirstPause. Each further pause is twice as long as
// the one before it, up to sudoLongestPause.
const (
	sudoFirstPause   = 5 * time.Second
	sudoLongestPause = 30 * time.Second
)

const (
	// lastLineChars is the longest line in a heartbeat, in characters.
	lastLineChars = 200
	// lastLineKept leaves room for a release token that starts within lastLineChars, so that it is found
	// and not cut in half.
	lastLineKept = lastLineChars + 56
)

// sudoActivity records what a running sudo command does, for its heartbeats.
type sudoActivity struct {
	hidden   []string      // A line with any of these is never shown.
	released chan struct{} // Closed once the command may run.

	mu         sync.Mutex
	releasedAt time.Time
	outputAt   time.Time // Of the last output; zero if there was none.
	bytes      int64
	lastLine   string
}

func newSudoActivity(releaseToken string) *sudoActivity {
	// A process list shows the command line of the gate, with all of its tokens. It may be cut off, so look
	// for the start of the markers. The release token always comes after one of them there.
	return &sudoActivity{hidden: []string{"GH-AUTH-", "GH-READY-", releaseToken}, released: make(chan struct{})}
}

// newBuffer returns a terminal buffer that also reports its lines. It takes them from the filtered text,
// which is exactly what the final result shows. The redactor holds back the last 100 characters and
// everything in a private key block, so a heartbeat is a line or two behind. Reading any earlier stage
// instead would be more current, but could show half of a secret that is not recognizable yet.
func (a *sudoActivity) newBuffer(limit int) *TerminalOutputBuffer {
	b := &TerminalOutputBuffer{}
	var line []rune // Printable start of the current line.
	b.init(limit, func(text string) {
		b.OutputBuffer.Append(text)
		for _, c := range text {
			if c == '\n' {
				a.setLastLine(line)
				line = line[:0]
				continue
			}
			if unicode.IsSpace(c) {
				c = ' '
			}
			// Other line breaks and control characters must not reach the terminal of the user.
			if unicode.IsPrint(c) && len(line) < lastLineKept && (c != ' ' || len(line) > 0) {
				line = append(line, c)
			}
		}
	})
	return b
}

func (a *sudoActivity) setLastLine(line []rune) {
	text := string(line)
	if text == "" || slices.ContainsFunc(a.hidden, func(token string) bool { return strings.Contains(text, token) }) {
		return
	}
	text = strings.TrimSpace(firstRunes(text, lastLineChars))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastLine = text
}

// release records that the command runs from now on. It must be called at most once.
func (a *sudoActivity) release() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releasedAt = time.Now()
	close(a.released)
}

func (a *sudoActivity) snapshot() events.SudoActivity {
	a.mu.Lock()
	defer a.mu.Unlock()
	now, active := time.Now(), a.releasedAt
	if !a.outputAt.IsZero() {
		active = a.outputAt
	}
	return events.SudoActivity{
		ElapsedMS: now.Sub(a.releasedAt).Milliseconds(), IdleMS: now.Sub(active).Milliseconds(),
		OutputBytes: a.bytes, LastLine: a.lastLine,
	}
}

// startHeartbeat reports the activity to the event sink of ctx, if there is one, from the release of the
// command until stop is called, which must happen exactly once. stop returns at once, while an event may
// still be on its way to a slow client. After stop, wait returns once no event can follow anymore.
func (a *sudoActivity) startHeartbeat(ctx context.Context) (stop, wait func()) {
	if events.SinkFrom(ctx) == nil {
		return func() {}, func() {}
	}
	quit := make(chan struct{})
	var running sync.WaitGroup
	running.Go(func() {
		select {
		case <-a.released:
		case <-quit:
			return
		}
		for pause := sudoFirstPause; ; pause = min(2*pause, sudoLongestPause) {
			select {
			case <-time.After(pause):
				events.EmitSudoProgress(ctx, a.snapshot())
			case <-quit:
				return
			}
		}
	})
	return func() { close(quit) }, running.Wait
}

// activityReader counts the output that is read through it.
type activityReader struct {
	io.Reader
	activity *sudoActivity
}

func (r activityReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.activity.mu.Lock()
		defer r.activity.mu.Unlock()
		r.activity.bytes += int64(n)
		r.activity.outputAt = time.Now()
	}
	return n, err
}
