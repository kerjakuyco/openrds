package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A Docker daemon that runs "commands" the way exec does: input until the
// client half-closes, output in frames, and the exit code on inspection.
func fakeExecDaemon(t *testing.T) (engineAPI, *[]string) {
	var mu sync.Mutex
	var cmds []string
	hang := make(chan struct{})
	exits := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		var spec struct {
			Cmd                                     []string
			AttachStdin, AttachStdout, AttachStderr bool
		}
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || !spec.AttachStdin || !spec.AttachStdout || !spec.AttachStderr {
			http.Error(w, `{"message":"bad exec spec"}`, 400)
			return
		}
		if r.PathValue("id") == "stopped" {
			w.WriteHeader(409)
			w.Write([]byte(`{"message":"container stopped is not running"}`))
			return
		}
		id := strings.Repeat(map[string]string{"orders": "a", "broken": "b", "slow": "c"}[r.PathValue("id")], 64)
		mu.Lock()
		cmds = append(cmds, r.PathValue("id")+": "+strings.Join(spec.Cmd, " "))
		exits[id] = map[bool]int{true: 2}[r.PathValue("id") == "broken"]
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"Id": id})
	})
	mux.HandleFunc("POST /exec/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		var start struct{ Detach, Tty bool }
		if r.Header.Get("Upgrade") != "tcp" || json.NewDecoder(r.Body).Decode(&start) != nil || start.Detach || start.Tty {
			http.Error(w, "not an attached start", 400)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		rw.Flush()
		if r.PathValue("id")[0] == 'c' { // never finishes
			io.Copy(io.Discard, rw)
			<-hang
			return
		}
		input, _ := io.ReadAll(rw) // until the client half-closes
		frame := func(stream byte, text string) {
			header := [8]byte{stream}
			binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
			rw.Write(header[:])
			rw.WriteString(text)
		}
		frame(1, "got: ")
		frame(2, "warning: something")
		frame(1, string(input))
		rw.Flush()
	})
	mux.HandleFunc("GET /exec/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"ExitCode": exits[r.PathValue("id")], "Running": false})
	})
	daemon := httptest.NewServer(mux)
	t.Cleanup(daemon.Close)
	t.Cleanup(func() { close(hang) }) // runs first
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", daemon.Listener.Addr().String())
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}}
	return engineAPI{client: client, dial: dial}, &cmds
}

func TestCommandsRunThroughTheEngineAPI(t *testing.T) {
	engine, cmds := fakeExecDaemon(t)
	cli := 0
	m := testManager(t, func(_ context.Context, _ []string, _ io.Reader, _ io.Writer, args ...string) error {
		cli++
		return nil
	})
	m.engine = engine
	out, err := m.engineClient(t.Context(), record{}, "orders", "psql -At", "SELECT 1;\n")
	if err != nil || out != "got: SELECT 1;\n" || cli != 0 {
		t.Fatalf("on the console's server: %q %v (docker ran %d times)", out, err, cli)
	}
	if !slices.Equal(*cmds, []string{"orders: sh -ec psql -At"}) {
		t.Fatalf("the command: %v", *cmds)
	}
	// A failing command reports what it wrote to stderr, like docker exec.
	if _, err := m.engineClient(t.Context(), record{}, "broken", "false", ""); err == nil || err.Error() != "docker: warning: something" {
		t.Fatalf("a failing command: %v", err)
	}
	if _, err := m.engineClient(t.Context(), record{}, "stopped", "true", ""); err == nil || !strings.Contains(err.Error(), "is not running") {
		t.Fatalf("a stopped container: %v", err)
	}
	// A command that hangs stops with its context.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := m.engineClient(ctx, record{}, "slow", "sleep 1000", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a command past its deadline: %v", err)
	}
	// Other servers still go through docker over SSH, never this socket.
	before := len(*cmds)
	if _, err := m.engineClient(t.Context(), record{instanceSpec: instanceSpec{Server: "s0000000a"}}, "orders", "true", ""); err == nil ||
		!strings.Contains(err.Error(), "not registered") || len(*cmds) != before {
		t.Fatalf("another server: %v %v", err, *cmds)
	}
}

func TestDemuxSplitsTheStreams(t *testing.T) {
	var in strings.Builder
	for _, f := range []struct {
		stream byte
		text   string
	}{{1, "a"}, {2, "b"}, {1, strings.Repeat("c", 70000)}, {0, "ignored"}, {2, "d"}} {
		header := [8]byte{f.stream}
		binary.BigEndian.PutUint32(header[4:], uint32(len(f.text)))
		in.Write(header[:])
		in.WriteString(f.text)
	}
	var stdout, stderr strings.Builder
	if err := demux(bufio.NewReader(strings.NewReader(in.String())), &stdout, &stderr); err != nil || stdout.String() != "a"+strings.Repeat("c", 70000) || stderr.String() != "bd" {
		t.Fatalf("demux: %v %d %q", err, stdout.Len(), stderr.String())
	}
	if err := demux(strings.NewReader(in.String()[:5]), io.Discard, io.Discard); err == nil {
		t.Fatal("a cut header is an error")
	}
}
