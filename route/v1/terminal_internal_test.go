package v1

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/gorilla/websocket"
)

func TestTerminalSideKeepsASaneSize(t *testing.T) {
	for value, want := range map[string]uint{"92": 92, "1": 1, "1000": 1000, "": 30, "0": 30, "-5": 30, "1001": 30, "1e3": 30, "abc": 30} {
		if got := terminalSide(value, 30); got != want {
			t.Errorf("terminalSide(%q) = %d, want %d", value, got, want)
		}
	}
}

// sendToTerminal sends each message to copyTerminalInput over a real socket, then closes it, and
// returns what the shell got and the sizes asked for.
func sendToTerminal(t *testing.T, resizeErr error, messages ...string) (string, [][2]uint) {
	t.Helper()
	logger.LogInitConsoleOnly()
	var shell bytes.Buffer
	var sizes [][2]uint
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			close(done)
			return
		}
		defer conn.Close()
		copyTerminalInput(conn, &shell, func(rows, cols uint) error {
			sizes = append(sizes, [2]uint{rows, cols})
			return resizeErr
		})
		close(done)
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	_ = conn.WriteMessage(websocket.BinaryMessage, []byte("ignored"))
	conn.Close()
	<-done
	return shell.String(), sizes
}

func TestCopyTerminalInputResizesTheShell(t *testing.T) {
	typed, sizes := sendToTerminal(t, nil, "ls\r", `{"type":"resize","cols":92,"rows":37}`, "nano .env\r")
	if typed != "ls\rnano .env\r" {
		t.Errorf("the shell got %q", typed)
	}
	if len(sizes) != 1 || sizes[0] != [2]uint{37, 92} {
		t.Errorf("resized to %v, want rows 37 cols 92", sizes)
	}
}

func TestCopyTerminalInputDropsAMalformedResize(t *testing.T) {
	typed, sizes := sendToTerminal(t, nil,
		`{"type":"resize","cols":0,"rows":37}`,
		`{"type":"resize","cols":92,"rows":-1}`,
		`{"type":"resize","cols":5000,"rows":37}`,
		`{"type":"resize","cols":"92","rows":37}`,
		`{"type":"resize","cols":92.5,"rows":37}`,
		`{"type":"resize"}`,
	)
	if typed != "" || len(sizes) != 0 {
		t.Errorf("a size that cannot be one: the shell got %q, resized to %v", typed, sizes)
	}
}

func TestCopyTerminalInputTypesOtherJSON(t *testing.T) {
	// a pasted JSON object is text for the shell, not a message to the server
	typed, sizes := sendToTerminal(t, nil, `{"a":1}`, `"resize"`, `[1,2]`)
	if typed != `{"a":1}"resize"[1,2]` || len(sizes) != 0 {
		t.Errorf("the shell got %q, resized to %v", typed, sizes)
	}
}

func TestCopyTerminalInputGoesOnAfterAFailedResize(t *testing.T) {
	typed, sizes := sendToTerminal(t, errors.New("exec gone"), `{"type":"resize","cols":80,"rows":24}`, "exit\r")
	if typed != "exit\r" || len(sizes) != 1 {
		t.Errorf("the shell got %q, resized to %v", typed, sizes)
	}
}
