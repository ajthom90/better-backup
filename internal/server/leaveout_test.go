package server_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ajthom90/better-backup/internal/adminclient"
	"github.com/ajthom90/better-backup/internal/agent"
	"github.com/ajthom90/better-backup/internal/api"
	"github.com/ajthom90/better-backup/internal/server"
	"github.com/ajthom90/better-backup/internal/tree"
)

// TestLeaveOut unticks a folder inside a backed-up folder on one machine
// of a policy. That machine's backup must skip it, and the backup of the
// other machine, which has its own list, must not.
func TestLeaveOut(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	data := t.TempDir()
	srv, stop := startServer(t, server.Config{DataDir: data, Listen: "127.0.0.1:0", Log: log, Tick: 100 * time.Millisecond})
	defer stop()
	base := "https://" + srv.Addr()
	var af server.AdminFile
	readJSON(t, filepath.Join(data, "admin.json"), &af)
	admin, err := adminclient.New(base, af.Token, af.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t, admin}

	ids := map[string]string{}
	for _, name := range []string{"one", "two"} {
		var tok api.EnrollToken
		e.do("POST", "/api/v1/enroll-tokens", nil, &tok)
		dir := t.TempDir()
		cfg, err := agent.Enroll(dir, base, tok.Token, tok.Fingerprint, name)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = cfg.AgentID
		ag, err := agent.New(dir, log)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { ag.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
	}

	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "keep"), 0o755)
	os.MkdirAll(filepath.Join(src, "skip", "deep"), 0o755)
	os.WriteFile(filepath.Join(src, "keep", "a.txt"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(src, "skip", "b.txt"), []byte("b"), 0o644)
	os.WriteFile(filepath.Join(src, "skip", "deep", "c.txt"), []byte("c"), 0o644)

	var pol api.Policy
	e.do("POST", "/api/v1/policies", api.Policy{Name: "documents", AgentIDs: []string{ids["one"], ids["two"]},
		Paths: []string{src}, LeaveOut: []string{filepath.Join(src, "skip")},
		PerMachine: map[string]*api.Sources{ids["two"]: {Paths: []string{src}}}, Enabled: true}, &pol)
	if len(pol.LeaveOut) != 1 || len(pol.PerMachine[ids["two"]].LeaveOut) != 0 {
		t.Fatalf("what is left out was not saved as sent: %+v", pol)
	}
	e.do("POST", "/api/v1/policies/"+pol.ID+"/run", nil, nil)
	deadline := time.Now().Add(60 * time.Second)
	for {
		var jobs []api.Job
		e.do("GET", "/api/v1/jobs?limit=50", nil, &jobs)
		busy := 0
		for _, j := range jobs {
			if j.Status == api.StatusQueued || j.Status == api.StatusRunning {
				busy++
			}
			if j.Status == api.StatusFailed {
				t.Fatalf("job failed: %s", j.Error)
			}
		}
		if busy == 0 && len(jobs) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the backups did not finish")
		}
		time.Sleep(50 * time.Millisecond)
	}
	var snaps []tree.Snapshot
	e.do("GET", "/api/v1/snapshots", nil, &snaps)
	files := map[string]int64{}
	for _, s := range snaps {
		files[s.AgentID] = int64(s.Stats.Files)
	}
	if files[ids["one"]] != 1 || files[ids["two"]] != 3 {
		t.Fatalf("files backed up: %d on the machine that leaves a folder out (want 1), %d on the other (want 3)", files[ids["one"]], files[ids["two"]])
	}
}
