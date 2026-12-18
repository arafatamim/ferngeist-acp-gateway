package session

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/arafatamim/ferngeist-acp-gateway/internal/runtime"
	"github.com/coder/websocket"
)

// slowLinkRate models a phone on a relayed link: slow enough that one large
// replay frame outlasts coder/websocket's fixed 5s window to answer a ping.
const slowLinkRate = 384 << 10 // bytes per second

type slowListener struct{ net.Listener }

func (l slowListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return slowConn{c}, nil
}

type slowConn struct{ net.Conn }

func (c slowConn) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(len(p)) * time.Second / slowLinkRate)
	return c.Conn.Write(p)
}

// clientLink is a pump bound to a real, compressed WebSocket client, with the
// agent's stdout under the test's control.
type clientLink struct {
	client  *websocket.Conn
	agent   *io.PipeWriter
	readErr chan error // the server reader's exit, as the ACP proxy loop would see it
}

func newClientLink(t *testing.T, ctx context.Context, wrap func(net.Listener) net.Listener) clientLink {
	t.Helper()
	serverCh := make(chan *websocket.Conn, 1)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover})
		if err != nil {
			return
		}
		serverCh <- c
	}))
	s.Listener = wrap(s.Listener)
	s.Start()
	t.Cleanup(s.Close)

	client, _, err := websocket.Dial(ctx, "ws://"+s.Listener.Addr().String()+"/", &websocket.DialOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close(websocket.StatusNormalClosure, "") })
	client.SetReadLimit(-1)
	sc := <-serverCh
	t.Cleanup(func() { _ = sc.Close(websocket.StatusNormalClosure, "") })

	// The server's reader is what answers client pings, as the ACP proxy loop does.
	readErr := make(chan error, 1)
	go func() {
		_, _, err := sc.Read(ctx)
		readErr <- err
	}()

	stdout, agent := io.Pipe()
	t.Cleanup(func() { _ = agent.Close() })
	pump := &StdioPump{
		proc:      &runtime.Process{Stdin: nopWriteCloser{}, Stdout: stdout},
		runtimeID: "rt-client-link",
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if !pump.Bind(sc, pump.Attach()) {
		t.Fatal("Bind after Attach should succeed")
	}
	go pump.StdoutDrainLoop(ctx)
	return clientLink{client: client, agent: agent, readErr: readErr}
}

// TestClientPingSurvivesLargeFrameOnSlowLink reproduces the Codex session/load
// failure: a replayed image tool call is one multi-MB frame, and the client
// pings while it is on the wire. The gateway must answer the ping (the reader
// otherwise dies with "failed to write control frame opPong") and still deliver
// the frame intact.
func TestClientPingSurvivesLargeFrameOnSlowLink(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	link := newClientLink(t, ctx, func(l net.Listener) net.Listener { return slowListener{l} })

	raw := make([]byte, 3<<20)
	_, _ = rand.Read(raw)
	frame := `{"image":"` + base64.StdEncoding.EncodeToString(raw) + `"}`
	go func() { _, _ = link.agent.Write([]byte(frame + "\n")) }()

	got := make(chan string, 1)
	go func() {
		_, b, _ := link.client.Read(ctx)
		got <- string(b)
	}()
	time.Sleep(time.Second) // let the frame get onto the wire before pinging

	// Past the server's 5s pong window, so an unanswered ping fails here.
	pingCtx, pingCancel := context.WithTimeout(ctx, 7*time.Second)
	defer pingCancel()
	if err := link.client.Ping(pingCtx); err != nil {
		t.Fatalf("client ping went unanswered during the frame write: %v (server reader: %v)", err, drained(link.readErr))
	}
	if b := <-got; b != frame {
		t.Fatalf("client received %d bytes, want the %d-byte frame (server reader: %v)", len(b), len(frame), drained(link.readErr))
	}
}

func drained(ch chan error) error {
	select {
	case err := <-ch:
		return err
	default:
		return nil
	}
}
