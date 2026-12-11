package v1

import (
	"encoding/json"
	"io"
	"strconv"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
)

// maxTerminalSide bounds the rows and columns the browser may ask for.
const maxTerminalSide = 1000

// terminalSide reads a number of rows or columns the browser sent, or gives fallback.
func terminalSide(value string, fallback uint) uint {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > maxTerminalSide {
		return fallback
	}
	return uint(n)
}

// copyTerminalInput writes what the browser types to the shell until the socket
// closes. A resize message ({"type":"resize","cols":N,"rows":N}, what the
// dashboard sends when its terminal changes size) resizes the shell's terminal
// instead: without it, a full screen program such as nano draws for a size the
// browser does not show, and the line it edits is not the line on screen (#299).
func copyTerminalInput(conn *websocket.Conn, shell io.Writer, resize func(rows, cols uint) error) {
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(data, &head) == nil && head.Type == "resize" {
			var size struct {
				Cols int `json:"cols"`
				Rows int `json:"rows"`
			}
			// a size that cannot be one is dropped, never typed into the shell
			if json.Unmarshal(data, &size) != nil || size.Cols < 1 || size.Cols > maxTerminalSide || size.Rows < 1 || size.Rows > maxTerminalSide {
				continue
			}
			if err := resize(uint(size.Rows), uint(size.Cols)); err != nil {
				logger.Error("failed to resize the shell's terminal", zap.Error(err))
			}
			continue
		}
		// as before: a write to a shell that has ended fails until the browser closes
		_, _ = shell.Write(data)
	}
}
