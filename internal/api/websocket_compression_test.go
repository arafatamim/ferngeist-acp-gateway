package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestTurnStreamNegotiatesCompressionWhenOffered protects the compression
// contract at the real boundary: `GET /v1/turns/stream` serves a client that
// offers permessage-deflate (every OkHttp since 4.5, so the Ferngeist app)
// with the extension negotiated. The path is chosen because it is the cheapest
// gateway WebSocket to open end to end; the ACP socket shares the same accept
// options and carries the history replay this exists for.
func TestTurnStreamNegotiatesCompressionWhenOffered(t *testing.T) {
	server := newTestServer()
	_, device, httpSrv := newTurnStreamServer(t, server)

	header := http.Header{}
	header.Set("Authorization", "Bearer "+device.Token)
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/v1/turns/stream"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader:      header,
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		t.Fatalf("websocket.Dial(%s) error = %v", wsURL, err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	extensions := resp.Header.Get("Sec-WebSocket-Extensions")
	if !strings.Contains(extensions, "permessage-deflate") {
		t.Fatalf("Sec-WebSocket-Extensions = %q, want permessage-deflate", extensions)
	}
	// The negotiated extension must still carry the stream intact.
	readTurnStreamOpen(t, conn)
}
