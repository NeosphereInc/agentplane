package export

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/NeosphereInc/agentplane/profile/internal/attributes"
)

// Frames are length-prefixed and bounded so a partial write from a dying
// producer cannot consume bytes from another producer's stream.
const maxFrame = 1 << 20

type frame struct {
	Version  int         `json:"version,omitempty"`
	Clock    int64       `json:"clock,omitempty"`
	Sequence uint64      `json:"sequence,omitempty"`
	Events   []wireEvent `json:"events,omitempty"`
	Done     bool        `json:"done,omitempty"`
	Lost     uint64      `json:"lost,omitempty"`
}
type wireEvent struct {
	Attributes                map[string]string `json:",omitempty"`
	Trace, Span, Parent, Name string
	Start, End                int64
	Flow, Dispatch            string `json:",omitempty"`
	Enclosed                  bool   `json:",omitempty"`
	In, Out                   *int64
	Failed, Begin             bool
}

var errFrameTooLarge = errors.New("trace frame too large")

func writeFrame(w io.Writer, f frame) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(data) > maxFrame {
		return errFrameTooLarge
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(data)))
	parts := net.Buffers{head[:], data}
	_, err = parts.WriteTo(w)
	return err
}

func readFrame(r io.Reader) (frame, error) {
	var f frame
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return f, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n == 0 || n > maxFrame {
		return f, errors.New("invalid trace frame size")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return f, err
	}
	if err := json.Unmarshal(buf, &f); err != nil {
		return f, errors.New("invalid trace frame")
	}
	return f, nil
}

func privateDir(path string) error {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0077 != 0 {
		return errors.New("trace socket requires an owner-private directory")
	}
	stat, ok := dir.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return errors.New("trace socket directory must belong to this user")
	}
	return nil
}

type socket struct {
	conn     net.Conn
	anchor   time.Time
	clock    int64
	sequence uint64
	broken   bool
}

func openSocket(ctx, life context.Context, path string) (*socket, error) {
	if err := privateDir(path); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return nil, errors.New("trace socket is unavailable")
	}
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, errors.New("trace listener is unavailable")
	}
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	start := time.Now()
	if err := writeFrame(conn, frame{Version: 1}); err != nil {
		conn.Close()
		return nil, errors.New("trace listener handshake failed")
	}
	reply, err := readFrame(conn)
	elapsed := time.Since(start)
	if err != nil || reply.Version != 1 || reply.Clock <= 0 {
		conn.Close()
		return nil, errors.New("trace listener handshake failed")
	}
	// Hand off cancellation ownership atomically: once Open succeeds, a
	// canceled enabling request can no longer close this live capture.
	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	conn.SetDeadline(time.Time{})
	// Cancel immediately interrupts a blocked write or final acknowledgement.
	context.AfterFunc(life, func() { conn.Close() })
	return &socket{conn: conn, anchor: start.Add(elapsed / 2), clock: reply.Clock}, nil
}

func (s *socket) send(ctx context.Context, items []item) error {
	if s.broken || ctx.Err() != nil {
		return errors.New("trace socket disconnected")
	}
	events := make([]wireEvent, 0, len(items))
	for _, i := range items {
		e := i.event
		w := wireEvent{Trace: e.TraceID, Span: e.SpanID, Parent: e.ParentSpanID, Name: e.Name, Start: s.clock + int64(e.Start.Sub(s.anchor)), In: e.TokensIn, Out: e.TokensOut, Failed: e.Failed, Begin: i.begin, Attributes: e.Attributes}
		w.Flow, w.Dispatch, w.Enclosed = e.ParentFlowID, i.dispatch, e.Enclosed
		if !i.begin && i.dispatch == "" {
			w.End = w.Start + int64(e.End.Sub(e.Start))
		}
		events = append(events, w)
	}
	s.conn.SetWriteDeadline(time.Now().Add(time.Second))
	if err := s.writeEvents(events); err != nil {
		s.broken = true
		s.conn.Close()
		return errors.New("failed to write trace batch")
	}
	return nil
}

// JSON escaping can make a full event batch larger than one bounded frame.
// Split only on a size error, which writeFrame returns before writing any bytes.
func (s *socket) writeEvents(events []wireEvent) error {
	err := writeFrame(s.conn, frame{Sequence: s.sequence + 1, Events: events})
	if err == errFrameTooLarge && len(events) > 1 {
		mid := len(events) / 2
		if err := s.writeEvents(events[:mid]); err != nil {
			return err
		}
		return s.writeEvents(events[mid:])
	}
	if err == nil {
		s.sequence++
	}
	return err
}

func (s *socket) finish(ctx context.Context, lost uint64) error {
	defer s.conn.Close()
	if s.broken || ctx.Err() != nil {
		return errors.New("trace socket closed without acknowledgement")
	}
	s.conn.SetDeadline(time.Now().Add(time.Second))
	if err := writeFrame(s.conn, frame{Done: true, Lost: lost, Sequence: s.sequence + 1}); err != nil {
		return errors.New("trace listener disconnected before acknowledgement")
	}
	reply, err := readFrame(s.conn)
	if err != nil || !reply.Done || reply.Lost != 0 {
		return errors.New("trace listener reported incomplete delivery")
	}
	return nil
}

// Listen owns one capture until ctx is canceled. The output is created
// exclusively and the socket is removed only when its identity still matches.
func Listen(ctx context.Context, path, output string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := privateDir(path); err != nil {
		return err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return errors.New("could not bind trace socket; use an unused path")
	}
	l.SetUnlinkOnClose(false)
	defer l.Close()
	owned, err := os.Lstat(path)
	if err != nil {
		return err
	}
	defer func() {
		current, err := os.Lstat(path)
		if err == nil && os.SameFile(owned, current) {
			_ = os.Remove(path)
		}
	}()
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	file, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("could not create trace output; use a new file")
	}
	err = ServePerfetto(ctx, l, file)
	return errors.Join(err, file.Sync(), file.Close())
}

// ServePerfetto consumes producers on a bound, private Unix listener and writes
// one Perfetto stream. Cancellation stops acceptance and drains active producers.
// The caller owns the output and closes the listener when this function returns.
func ServePerfetto(ctx context.Context, l *net.UnixListener, output io.Writer) error {
	writer := newTrace(output)
	if err := writer.flush(); err != nil {
		return err
	}
	life, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(life, func() { l.Close() })
	defer stop()
	var clients sync.WaitGroup
	var active sync.Map
	var next uint32
	for {
		conn, err := l.Accept()
		if err != nil {
			if life.Err() == nil {
				writer.issue("trace listener accept failed")
			}
			break
		}
		next++
		seq := next
		active.Store(conn, true)
		clients.Add(1)
		go func() {
			defer clients.Done()
			defer active.Delete(conn)
			defer conn.Close()
			writer.consume(conn, seq)
			if writer.flush() != nil {
				cancel()
			}
		}()
	}
	drained := make(chan struct{})
	go func() { clients.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(time.Second):
		active.Range(func(k, v any) bool { k.(net.Conn).Close(); return true })
		<-drained
	}
	return errors.Join(writer.flush(), writer.status())
}

func (t *traceFile) consume(c net.Conn, seq uint32) {
	c.SetDeadline(time.Now().Add(2 * time.Second))
	hello, err := readFrame(c)
	if err != nil || hello.Version != 1 {
		t.issue("incomplete producer handshake")
		return
	}
	if err := writeFrame(c, frame{Version: 1, Clock: t.now()}); err != nil {
		return
	}
	c.SetDeadline(time.Time{})
	reader := bufio.NewReaderSize(c, 32<<10)
	p := newProducer(t, seq)
	defer p.drainOpen()
	var number, invalid uint64
	for {
		f, err := readFrame(reader)
		if err != nil {
			t.issue("producer disconnected before final frame")
			return
		}
		number++
		if f.Sequence != number {
			t.issue("missing producer batch")
			return
		}
		if f.Done {
			lost := f.Lost + uint64(len(p.open)) + invalid
			if lost != 0 {
				t.issue(fmt.Sprintf("producer incomplete: %d dropped events or open scopes", lost))
			}
			if t.flush() != nil {
				lost++
			}
			c.SetWriteDeadline(time.Now().Add(time.Second))
			_ = writeFrame(c, frame{Done: true, Lost: lost})
			return
		}
		if len(f.Events) == 0 || len(f.Events) > batchSize {
			t.issue("invalid trace batch")
			return
		}
		for _, e := range f.Events {
			if !validEvent(e) {
				invalid++
				t.issue("invalid trace event")
				continue
			}
			if len(e.Attributes) != 0 {
				e.Attributes = attributes.Snapshot(e.Attributes)
			}
			if !p.accept(e) {
				invalid++
				t.issue("duplicate span begin or missing dispatch source")
			}
		}
		if t.flush() != nil {
			return
		}
	}
}
