package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"syscall"
)

type state struct {
	Ok struct {
		Workspaces []struct {
			Output         string  `json:"output"`
			IsActive       bool    `json:"is_active"`
			IsFocused      bool    `json:"is_focused"`
			ActiveWindowID *uint64 `json:"active_window_id"`
		}
		Windows []struct {
			ID         uint64 `json:"id"`
			IsFloating bool   `json:"is_floating"`
		}
	}
	Err string
}

var (
	lastAuto = map[string]bool{} // last automatic state per display
	flipped  = map[string]bool{} // manual override per display
)

func setWaybar(output string, show bool) {
	sig := "-USR2" // hide
	if show {
		sig = "-USR1" // show
	}
	pattern := `^([^ ]*/)?waybar .*config-` + regexp.QuoteMeta(output) + `\.jsonc`
	if err := exec.Command("pkill", sig, "-f", pattern).Run(); err != nil {
		fmt.Fprintln(os.Stderr, "Waybar signal error:", output, err)
	}
}

func sendRequest(conn net.Conn, reader *bufio.Reader, request string) ([]byte, error) {
	if _, err := fmt.Fprintf(conn, "%q\n", request); err != nil {
		return nil, err
	}
	return reader.ReadBytes('\n')
}

func autoToggle(conn net.Conn, reader *bufio.Reader, overview, toggle bool) {
	var s state
	for _, req := range []string{"Workspaces", "Windows"} {
		data, err := sendRequest(conn, reader, req)
		if err == nil {
			err = json.Unmarshal(data, &s)
		}
		if err != nil || s.Err != "" {
			fmt.Fprintln(os.Stderr, req, "request failed:", err, s.Err)
			return
		}
	}

	floating := map[uint64]bool{}
	for _, w := range s.Ok.Windows {
		floating[w.ID] = w.IsFloating
	}

	for _, ws := range s.Ok.Workspaces {
		if !ws.IsActive {
			continue
		}
		id := ws.ActiveWindowID
		show := overview || id == nil || floating[*id]

		// A change in automatic state cancels the manual override.
		if prev, ok := lastAuto[ws.Output]; ok && prev != show {
			delete(flipped, ws.Output)
		}
		lastAuto[ws.Output] = show

		if toggle && ws.IsFocused {
			flipped[ws.Output] = !flipped[ws.Output]
		}
		setWaybar(ws.Output, show != flipped[ws.Output])
	}
}

func dial() net.Conn {
	conn, err := net.Dial("unix", os.Getenv("NIRI_SOCKET"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "Dial error:", err)
		os.Exit(1)
	}
	return conn
}

func main() {
	// Register first, so an early toggle doesn't kill the program.
	toggles := make(chan os.Signal, 1)
	signal.Notify(toggles, syscall.SIGUSR1)

	stream := dial()
	defer stream.Close()

	requests := dial()
	defer requests.Close()
	reader := bufio.NewReader(requests)

	if _, err := fmt.Fprintln(stream, `"EventStream"`); err != nil {
		fmt.Fprintln(os.Stderr, "Write error:", err)
		os.Exit(1)
	}

	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	lines := make(chan []byte)
	go func() {
		for scanner.Scan() {
			// Copy, because the scanner reuses its buffer.
			lines <- append([]byte(nil), scanner.Bytes()...)
		}
		close(lines)
	}()

	overview := false
	autoToggle(requests, reader, overview, false)

	for {
		select {
		case <-toggles:
			autoToggle(requests, reader, overview, true)

		case line, ok := <-lines:
			if !ok {
				fmt.Fprintln(os.Stderr, "Event stream closed:", scanner.Err())
				os.Exit(1)
			}
			var event map[string]json.RawMessage
			if err := json.Unmarshal(line, &event); err != nil {
				fmt.Fprintln(os.Stderr, "Unmarshal error:", err)
				continue
			}
			for name, body := range event {
				switch name {
				case "OverviewOpenedOrClosed":
					var ov struct {
						IsOpen bool `json:"is_open"`
					}
					if err := json.Unmarshal(body, &ov); err != nil {
						fmt.Fprintln(os.Stderr, "Overview error:", err)
						continue
					}
					overview = ov.IsOpen
					autoToggle(requests, reader, overview, false)

				case "WorkspacesChanged", "WorkspaceActivated", "WorkspaceActiveWindowChanged",
					"WindowsChanged", "WindowOpenedOrChanged", "WindowClosed", "WindowFocusChanged":
					autoToggle(requests, reader, overview, false)
				}
			}
		}
	}
}
