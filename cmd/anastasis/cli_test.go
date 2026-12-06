package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rationislabs/anastasis/internal/api"
)

// fakePodman answers every engine call with an empty success: no containers
// exist, creates return an id. Enough for the controller to accept commands.
func fakePodman(t *testing.T, dir string) string {
	t.Helper()
	sock := filepath.Join(dir, "p")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			io.WriteString(w, "[]")
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			io.WriteString(w, `{"Id":"new"}`)
		default:
			io.WriteString(w, "{}")
		}
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return sock
}

// The CLI end to end: serve on a socket, drive it with up -d, scale,
// rollout restart, status and down, then stop serve with SIGTERM as systemd
// would.
func TestServeAndCommandsOverTheSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "cli") // short path: unix socket names max out near 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a")
	engine := fakePodman(t, dir)
	served := make(chan error, 1)
	go func() {
		served <- run([]string{"--socket", sock, "serve", "--state", filepath.Join(dir, "state.json"), "--runtime", engine})
	}()
	cl := api.NewClient(sock)
	for i := 0; ; i++ {
		if _, err := cl.Status(""); err == nil {
			break
		} else if i == 100 {
			t.Fatalf("serve never answered: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	compose := filepath.Join(dir, "compose.json")
	if err := os.WriteFile(compose, []byte(`{"name": "t", "services": {"web": {"image": "x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := func(args ...string) error { return run(append([]string{"--socket", sock}, args...)) }
	if err := cli("up", "-d", "-f", compose); err != nil {
		t.Fatalf("up: %v", err)
	}
	if err := cli("scale", "t", "web=2"); err != nil {
		t.Fatalf("scale: %v", err)
	}
	st, err := cl.Status("t")
	if err != nil || len(st.Services) != 1 || st.Services[0].Desired != 2 {
		t.Fatalf("status after scale: %+v %v", st, err)
	}
	for _, args := range [][]string{{"rollout", "restart", "t", "web"}, {"status", "t"}, {"down", "t", "--volumes"}} {
		if err := cli(args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if err := cli("down", "t"); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("down of a removed project: %v", err)
	}

	// The status calls above prove Serve is running, so its signal handler is in place.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve after SIGTERM: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop on SIGTERM")
	}
}

func TestServeRefusesAStateFileItCannotOpen(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "state.json")
	if err := os.WriteFile(bad, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--socket", filepath.Join(dir, "a"), "serve", "--state", bad}); err == nil {
		t.Fatal("serve started on a corrupt state file")
	}
}
