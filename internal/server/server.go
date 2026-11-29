// Package server implements the better-backup server: it owns the
// repository, hands jobs to agents, enforces schedules and retention, and
// serves the admin API and web UI.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/ajthom90/better-backup/internal/api"
	"github.com/ajthom90/better-backup/internal/keys"
	"github.com/ajthom90/better-backup/internal/logring"
	"github.com/ajthom90/better-backup/internal/repo"
	"github.com/ajthom90/better-backup/internal/searchindex"
	"github.com/ajthom90/better-backup/internal/tree"
)

// Version is set at build time.
var Version = "dev"

//go:embed ui/index.html
var uiFS embed.FS

// Config configures a server.
type Config struct {
	DataDir string // server state: database, CA, admin credentials
	RepoDir string // repository; default DataDir/repo
	Listen  string // default ":8443"
	// TLSNames are extra DNS names or IPs for the server certificate.
	TLSNames []string
	// Passphrase protects the repository master key. If empty, a random
	// key is generated on first start and kept in DataDir/repo.key.
	Passphrase string
	Log        *slog.Logger
	// RecoveryISO is the recovery disc image to hand out. Default:
	// DataDir/recovery.iso, then the copy installed with the server.
	RecoveryISO string
	// RecoveryISOArm64 is the recovery disc image for ARM64 machines.
	// Default: DataDir/recovery-arm64.iso, then the installed copy.
	RecoveryISOArm64 string

	// UpdateURL lists the published releases, in the form of the GitHub
	// API. The server reads it to tell the administrator of a newer
	// version; empty, it never asks. bb-server sets DefaultUpdateURL.
	UpdateURL string

	// Tick is how often schedules and timeouts are checked.
	Tick time.Duration
	// ProtectionWait is how long a change that weakens the ransomware
	// protection waits before it applies. Default: three days. Negative:
	// not at all, which is for tests; no command-line flag sets it.
	ProtectionWait time.Duration
}

// AdminFile is written to the data directory so the CLI on the same
// machine can reach the server without configuration.
type AdminFile struct {
	URL         string `json:"url"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint"`
}

// Server is a running better-backup server.
type Server struct {
	cfg  Config
	log  *slog.Logger
	db   *sql.DB
	repo *repo.Repo
	ca   *authority
	fp   string
	enc  *zstd.Encoder
	dec  *zstd.Decoder
	ln   net.Listener
	http *http.Server

	mu sync.Mutex
	// vmwareMu is held while the list of VMware servers is changed.
	vmwareMu sync.Mutex
	snaps    map[string]*tree.Snapshot
	// trashed are the snapshots that were deleted and can still be
	// brought back. Their data is kept like that of the others.
	trashed map[string]*tree.Snapshot
	// jobData is what was measured of the chunks each running job sent.
	jobData map[string]*jobData
	running map[string]string // agent id -> its running job
	// updating are the agents installing a newer version of themselves;
	// their jobs wait. See agentupdate.go.
	updating map[string]updateHold
	// updateNext is when to look at the check for a newer server again
	// (Unix nanoseconds), updateBusy that it is asking. See
	// updatecheck.go.
	updateNext atomic.Int64
	updateBusy atomic.Bool
	maint      bool // GC or verify in progress: no agent jobs start
	// offsiteBusy is set while the offsite copy is being updated;
	// garbage collection waits for it.
	offsiteBusy bool
	wake        map[string]chan struct{}
	// queries are the questions waiting for agents; see browse.go.
	queries queryHub
	kick    chan struct{}
	stop    chan struct{} // closed at shutdown to release long polls
	mail    chan mailMsg  // alerts waiting to be sent
	// recovery holds the machines waiting at the recovery disc, and
	// isoLinks the short-lived download links for the disc image.
	recovery map[string]*recoverySession
	isoLinks map[string]isoLink
	// downloads are the short-lived links to files of a snapshot, and
	// reading counts the downloads and searches that are reading the
	// repository; garbage collection waits for them. gcRunning is set
	// while it runs.
	downloads map[string]*download
	reading   int
	// index is the index of file names, or nil if it could not be
	// opened. indexPending is how many snapshots are not in it yet,
	// indexReset that it is to be emptied and built again, and
	// indexCancel stops the snapshot that is being added.
	index        *searchindex.Index
	indexKick    chan struct{}
	indexPending int
	indexErr     string
	indexReset   bool
	indexCancel  context.CancelFunc
	gcRunning    bool

	// cert is the certificate the listener hands out. It is replaced
	// when the server's names change.
	cert   atomic.Pointer[tls.Certificate]
	logins loginGuard
	// cancelOffsite stops the offsite copy that is running, if one is.
	cancelOffsite context.CancelCauseFunc
	// lastUsage is when the repository's size was last recorded. Only
	// the background loop touches it.
	lastUsage time.Time
	// queue is what waits for the offsite copy, as last counted at
	// queueAt for a copy brought up to date at queueSince. Under mu.
	queue      api.OffsiteQueue
	queueAt    time.Time
	queueSince time.Time
	// stateDirty: something changed since the server's configuration
	// was last saved into the repository.
	stateDirty atomic.Bool
	// locked: the repository exists but its key is missing. Only the
	// pages that ask for the key work.
	locked bool
	// setupMu makes first-run steps happen one at a time.
	setupMu sync.Mutex
	// recover is the progress of a recovery from an offsite copy.
	recover *api.RecoveryProgress
	// restart, when set, is run by Run after Serve returns, before the
	// server starts again. cancel makes Serve return; ctx ends with it.
	restart func() error
	cancel  context.CancelFunc
	ctx     context.Context
}

// New opens, or on first start creates, the server state and repository.
func New(cfg Config) (*Server, error) {
	// What was chosen in the web UI wins over how the server was started.
	if pl := readPlace(cfg.DataDir); pl != nil {
		if pl.RepoDir != "" {
			cfg.RepoDir = pl.RepoDir
		}
		if pl.Listen != "" {
			cfg.Listen = pl.Listen
		}
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8443"
	}
	if cfg.RepoDir == "" {
		cfg.RepoDir = filepath.Join(cfg.DataDir, "repo")
	}
	// Keep the newest log lines for the web UI to show.
	cfg.Log = logring.Logger(cfg.Log)
	if cfg.Tick == 0 {
		cfg.Tick = 20 * time.Second
	}
	s := &Server{cfg: cfg, log: cfg.Log, snaps: map[string]*tree.Snapshot{}, trashed: map[string]*tree.Snapshot{}, jobData: map[string]*jobData{}, running: map[string]string{}, updating: map[string]updateHold{},
		wake: map[string]chan struct{}{}, kick: make(chan struct{}, 1), stop: make(chan struct{}), mail: make(chan mailMsg, 64),
		recovery: map[string]*recoverySession{}, isoLinks: map[string]isoLink{}, indexKick: make(chan struct{}, 1)}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	s.ctx = context.Background()
	pass, err := s.passphrase()
	switch {
	case errors.Is(err, errKeyMissing):
		// Start anyway: the web UI asks for the key.
		s.locked = true
		s.log.Warn("the repository exists but its key file is missing. Open the web page to enter the key, restore the key file, or set BB_REPO_PASSPHRASE",
			"repository", cfg.RepoDir, "key file", filepath.Join(cfg.DataDir, "repo.key"))
	case err != nil:
		return nil, err
	default:
		if !repo.Exists(cfg.RepoDir) {
			if err := repo.Init(cfg.RepoDir, pass); err != nil {
				return nil, err
			}
			s.log.Info("created a new repository", "dir", cfg.RepoDir)
		}
		if s.repo, err = repo.Open(cfg.RepoDir, pass); err != nil {
			return nil, err
		}
	}
	if s.db, err = openDB(cfg.DataDir); err != nil {
		if s.repo != nil {
			s.repo.Close()
		}
		return nil, err
	}
	if s.ca, err = loadOrCreateCA(filepath.Join(cfg.DataDir, "tls")); err != nil {
		s.Close()
		return nil, err
	}
	s.fp, _ = api.Fingerprint(s.ca.certPEM)
	s.enc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	s.dec, _ = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(repo.MaxChunkSize))

	if !s.locked {
		snaps, err := s.repo.LoadSnapshots()
		if err != nil {
			s.Close()
			return nil, err
		}
		for _, sn := range snaps {
			s.snaps[sn.ID] = sn
		}
		if err := s.sortTrash(); err != nil {
			s.Close()
			return nil, err
		}
		s.openIndex()
	}
	s.db.Exec(`DELETE FROM sessions WHERE expires < ?`, ms(time.Now()))
	s.db.Exec(`DELETE FROM audit WHERE time < ?`, ms(time.Now().Add(-auditKeep)))
	// Jobs that were running when the server last stopped cannot finish.
	if _, err := s.db.Exec(`UPDATE jobs SET status = ?, error = 'the server restarted while this job was running', finished = ? WHERE status = ?`,
		api.StatusFailed, ms(time.Now()), api.StatusRunning); err != nil {
		s.Close()
		return nil, err
	}
	// Machines that were at the recovery disc must announce themselves
	// again: their sessions lived in memory.
	if _, err := s.db.Exec(`UPDATE agents SET revoked = 1 WHERE recovery = 1`); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// passphrase returns the repository passphrase, creating a key file on
// first start when none was configured.
func (s *Server) passphrase() ([]byte, error) {
	if s.cfg.Passphrase != "" {
		return []byte(s.cfg.Passphrase), nil
	}
	path := filepath.Join(s.cfg.DataDir, "repo.key")
	b, err := os.ReadFile(path)
	if err == nil {
		return []byte(strings.TrimSpace(string(b))), nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if repo.Exists(s.cfg.RepoDir) {
		return nil, errKeyMissing
	}
	key := keys.RandomHex(32)
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		return nil, err
	}
	s.log.Warn("generated a repository key. Copy this file somewhere safe: without it the backups cannot be read", "file", path)
	return []byte(key), nil
}

// Close releases the database and repository.
func (s *Server) Close() error {
	var err error
	if s.index != nil {
		s.index.Close()
	}
	if s.db != nil {
		err = s.db.Close()
	}
	if s.repo != nil {
		if rerr := s.repo.Close(); err == nil {
			err = rerr
		}
	}
	return err
}

// Fingerprint returns the CA pin agents and the CLI use.
func (s *Server) Fingerprint() string { return s.fp }

// Listen binds the server's port. Addr is valid afterwards.
func (s *Server) Listen() error {
	if err := s.issueCert(); err != nil {
		return err
	}
	pool := x509.NewCertPool()
	pool.AddCert(s.ca.cert)
	ln, err := tls.Listen("tcp", s.cfg.Listen, &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return s.cert.Load(), nil
		},
		ClientCAs: pool,
		// Agents present a certificate; browsers and the CLI do not.
		ClientAuth: tls.VerifyClientCertIfGiven,
	})
	if err != nil {
		return err
	}
	s.ln = ln
	return s.writeAdminFile()
}

// Addr returns the listening address.
func (s *Server) Addr() string { return s.ln.Addr().String() }

func (s *Server) localURL() string {
	_, port, _ := net.SplitHostPort(s.Addr())
	return "https://localhost:" + port
}

// writeAdminFile creates the admin token on first start and records how
// to reach this server for the local CLI.
func (s *Server) writeAdminFile() error {
	path := filepath.Join(s.cfg.DataDir, "admin.json")
	var af AdminFile
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &af)
	}
	if af.Token == "" || s.setting("admin_token_hash") != hashToken(af.Token) {
		af.Token = keys.RandomHex(24)
		if err := s.setSetting("admin_token_hash", hashToken(af.Token)); err != nil {
			return err
		}
		s.log.Info("created the admin token", "file", path)
	}
	af.URL, af.Fingerprint = s.localURL(), s.fp
	b, _ := json.MarshalIndent(af, "", "  ")
	return os.WriteFile(path, b, 0o600)
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// Serve runs until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	if s.ln == nil {
		if err := s.Listen(); err != nil {
			return err
		}
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	s.mu.Lock()
	s.ctx, s.cancel = ctx, stop
	s.mu.Unlock()
	s.http = &http.Server{Handler: s.routes(), ReadHeaderTimeout: 30 * time.Second,
		ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)}
	bg, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if !s.locked {
		wg.Add(1)
		go func() { defer wg.Done(); s.background(bg) }()
		if s.index != nil {
			wg.Add(1)
			go func() { defer wg.Done(); s.indexLoop(bg) }()
		}
	}
	go s.mailer(s.stop)
	go func() {
		<-ctx.Done()
		close(s.stop)
		sctx, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		s.http.Shutdown(sctx)
	}()
	s.log.Info("better-backup server listening", "addr", s.Addr(), "version", Version, "fingerprint", s.fp)
	err := s.http.Serve(s.ln)
	cancel()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := uiFS.ReadFile("ui/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
		w.Write(b)
	})
	mux.HandleFunc("GET /ca.pem", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Write(s.ca.certPEM)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })

	mux.HandleFunc("GET /installers/{name}", s.handleInstallerFile)

	mux.HandleFunc("POST /agent/v1/enroll", s.handleEnroll)
	ag := func(pattern string, h func(http.ResponseWriter, *http.Request, *api.Agent)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			a, err := s.authAgent(r)
			if err != nil {
				fail(w, http.StatusUnauthorized, err.Error())
				return
			}
			h(w, r, a)
		})
	}
	ag("GET /agent/v1/jobs/next", s.handleNextJob)
	ag("POST /agent/v1/jobs/{id}/progress", s.handleProgress)
	ag("POST /agent/v1/jobs/{id}/complete", s.handleComplete)
	ag("POST /agent/v1/chunks/missing", s.handleMissing)
	ag("PUT /agent/v1/chunks/{id}", s.handlePutChunk)
	ag("GET /agent/v1/chunks/{id}", s.handleGetChunk)
	ag("GET /agent/v1/summary", s.handleAgentSummary)
	ag("POST /agent/v1/backup", s.handleAgentBackup)
	ag("GET /agent/v1/queries/next", s.handleNextQuery)
	ag("POST /agent/v1/queries/{id}", s.handleQueryAnswer)
	ag("GET /agent/v1/update", s.handleUpdateCheck)
	ag("POST /agent/v1/update", s.handleUpdateReport)

	// route registers an admin API call. role is the least role that
	// may make it. action, when set, is what the activity log says after
	// the call succeeded.
	route := func(pattern, role, action string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			p := s.authAdmin(r)
			if p == nil {
				fail(w, http.StatusUnauthorized, "sign in first: the session has ended or the token is wrong")
				return
			}
			if roleRank(p.role) < roleRank(role) {
				fail(w, http.StatusForbidden, "Your role ("+p.role+") does not allow this. It takes the role "+role+".")
				return
			}
			if action == "" {
				h(w, withPrincipal(r, p, nil))
				return
			}
			n := &auditNote{detail: s.subject(r)}
			sw := &statusWriter{ResponseWriter: w}
			h(sw, withPrincipal(r, p, n))
			if sw.status < 400 {
				s.audit(p.name, remoteHost(r), action, n.detail)
			}
		})
	}
	const viewer, operator, admin = api.RoleViewer, api.RoleOperator, api.RoleAdmin

	// Before anyone is signed in.
	mux.HandleFunc("GET /api/v1/setup", s.handleSetupStatus)
	mux.HandleFunc("POST /api/v1/setup", s.handleSetup)
	mux.HandleFunc("POST /api/v1/setup/recover", s.handleRecover)
	mux.HandleFunc("POST /api/v1/setup/unlock", s.handleUnlock)
	mux.HandleFunc("POST /api/v1/login", s.handleLogin)

	route("POST /api/v1/logout", viewer, "Signed out", s.handleLogout)
	route("GET /api/v1/me", viewer, "", s.handleMe)
	route("PUT /api/v1/me/password", viewer, "Changed their own password", s.handleMyPassword)
	route("GET /api/v1/users", admin, "", s.handleUsers)
	route("POST /api/v1/users", admin, "Added a user", s.handleCreateUser)
	route("PUT /api/v1/users/{id}", admin, "Changed a user", s.handleUpdateUser)
	route("DELETE /api/v1/users/{id}", admin, "Removed a user", s.handleDeleteUser)
	route("GET /api/v1/audit", admin, "", s.handleAudit)
	route("GET /api/v1/settings", admin, "", s.handleSettings)
	route("PUT /api/v1/settings", admin, "Changed the server's names", s.handleSaveSettings)
	route("PUT /api/v1/settings/place", admin, "Changed where the backups are kept or the server's port", s.handleSavePlace)
	route("POST /api/v1/settings/log", admin, "", s.handleServerLog)
	route("POST /api/v1/settings/repo-key", admin, "Downloaded the repository key", s.handleRepoKey)
	route("POST /api/v1/settings/admin-token", admin, "Replaced the admin token", s.handleNewAdminToken)

	route("GET /api/v1/update", viewer, "", s.handleServerUpdate)
	route("PUT /api/v1/update", admin, "Changed how the server checks for newer versions", s.handleSaveServerUpdate)
	route("POST /api/v1/update/check", operator, "", s.handleCheckServerUpdate)

	route("GET /api/v1/status", viewer, "", s.handleStatus)
	route("POST /api/v1/enroll-tokens", operator, "Created an enrollment token for a new agent", s.handleCreateToken)
	route("GET /api/v1/installers", operator, "", s.handleInstallers)
	route("GET /api/v1/agents", viewer, "", s.handleAgents)
	route("POST /api/v1/agents/{id}/browse", operator, "", s.handleBrowse)
	route("POST /api/v1/agents/{id}/dsrm", admin, "Restarted a domain controller into or out of Directory Services Restore Mode", s.handleDSRM)
	route("GET /api/v1/agent-updates", viewer, "", s.handleAgentUpdateSettings)
	route("PUT /api/v1/agent-updates", admin, "Changed whether agents update by themselves", s.handleSaveAgentUpdateSettings)
	route("PUT /api/v1/agents/{id}/update-mode", admin, "Changed whether an agent updates by itself", s.handleAgentUpdateMode)
	route("POST /api/v1/agents/{id}/update", operator, "Told an agent to update now", s.handleAgentUpdateNow)
	route("DELETE /api/v1/agents/{id}", operator, "Revoked an agent", s.handleRevokeAgent)
	route("GET /api/v1/policies", viewer, "", s.handlePolicies)
	route("POST /api/v1/policies", operator, "Created a policy", s.handleSavePolicy)
	route("PUT /api/v1/policies/{id}", operator, "Changed a policy", s.handleSavePolicy)
	route("DELETE /api/v1/policies/{id}", operator, "Deleted a policy", s.handleDeletePolicy)
	route("POST /api/v1/policies/{id}/run", operator, "Started a backup", s.handleRunPolicy)
	route("GET /api/v1/alerts", viewer, "", s.handleAlertSettings)
	route("PUT /api/v1/alerts", admin, "Changed the email alert settings", s.handleSaveAlertSettings)
	route("POST /api/v1/alerts/test", admin, "Sent a test email", s.handleTestAlert)
	route("GET /api/v1/jobs", viewer, "", s.handleJobs)
	route("GET /api/v1/jobs/{id}", viewer, "", s.handleJob)
	route("POST /api/v1/jobs/{id}/cancel", operator, "Cancelled a job", s.handleCancelJob)
	route("GET /api/v1/health", viewer, "", s.handleHealth)
	route("GET /api/v1/monitor", viewer, "", s.handleMonitorSettings)
	route("PUT /api/v1/monitor", admin, "Changed the checks the server runs on itself", s.handleSaveMonitorSettings)
	route("POST /api/v1/alerts/test-webhook", admin, "Sent a test message to the webhook", s.handleTestWebhook)
	route("POST /api/v1/alerts/test-ntfy", admin, "Sent a test notification to ntfy", s.handleTestNtfy)
	route("POST /api/v1/alerts/summary", admin, "", s.handleTestSummary)
	route("GET /api/v1/snapshots", viewer, "", s.handleSnapshots)
	route("GET /api/v1/snapshots/{id}", viewer, "", s.handleSnapshot)
	route("DELETE /api/v1/snapshots/{id}", admin, "Deleted a snapshot", s.handleDeleteSnapshot)
	route("GET /api/v1/protection", viewer, "", s.handleProtection)
	route("PUT /api/v1/protection", admin, "Changed the ransomware protection", s.handleSaveProtection)
	route("DELETE /api/v1/protection/pending", admin, "Cancelled the weakening of the ransomware protection", s.handleCancelProtection)
	route("GET /api/v1/deleted-snapshots", viewer, "", s.handleDeletedSnapshots)
	route("POST /api/v1/deleted-snapshots/{id}/restore", operator, "Brought back a deleted snapshot", s.handleUndelete)
	route("GET /api/v1/suspicions", viewer, "", s.handleSuspicions)
	route("POST /api/v1/suspicions/{id}/review", admin, "Said a backup that looked like ransomware was expected", s.handleReviewSuspicion)
	route("GET /api/v1/snapshots/{id}/ls", viewer, "", s.handleList)
	route("POST /api/v1/snapshots/{id}/download", operator, "Downloaded from a snapshot", s.handleDownloadLink)
	mux.HandleFunc("GET /api/v1/downloads/{ticket}", s.handleDownload) // the ticket is the permission
	route("GET /api/v1/search", viewer, "", s.handleSearch)
	route("GET /api/v1/search/index", viewer, "", s.handleSearchIndex)
	route("POST /api/v1/search/index/rebuild", admin, "Had the index of file names built again", s.handleRebuildIndex)
	route("POST /api/v1/restores", operator, "Started a restore", s.handleRestore)
	route("GET /api/v1/vmware-servers", viewer, "", s.handleVMwareServers)
	route("POST /api/v1/vmware-servers", admin, "Added a VMware server", s.handleSaveVMwareServer)
	route("PUT /api/v1/vmware-servers/{id}", admin, "Changed a VMware server", s.handleSaveVMwareServer)
	route("DELETE /api/v1/vmware-servers/{id}", admin, "Removed a VMware server", s.handleDeleteVMwareServer)
	route("GET /api/v1/m365-tenants", viewer, "", s.handleM365Tenants)
	route("POST /api/v1/m365-tenants", admin, "Added a Microsoft 365 tenant", s.handleSaveM365Tenant)
	route("PUT /api/v1/m365-tenants/{id}", admin, "Changed a Microsoft 365 tenant", s.handleSaveM365Tenant)
	route("DELETE /api/v1/m365-tenants/{id}", admin, "Removed a Microsoft 365 tenant", s.handleDeleteM365Tenant)
	route("GET /api/v1/m365-tenants/{id}/users", operator, "", s.handleM365Users)
	route("POST /api/v1/m365-tenants/test", admin, "", s.handleTestM365Tenant)
	route("GET /api/v1/offsite", viewer, "", s.handleOffsite)
	route("PUT /api/v1/offsite", admin, "Changed the offsite copy settings", s.handleSaveOffsite)
	route("POST /api/v1/offsite/test", admin, "Tested the offsite copy", s.handleTestOffsite)
	route("POST /api/v1/offsite/run", operator, "Started the offsite copy", s.handleRunOffsite)
	mux.HandleFunc("POST /agent/v1/recovery/sessions", s.handleRecoveryHello)
	mux.HandleFunc("POST /agent/v1/recovery/sessions/{id}/poll", s.handleRecoveryPoll)
	mux.HandleFunc("GET /dl/recovery/{ticket}", s.handleRecoveryDownload)
	route("GET /api/v1/recovery", viewer, "", s.handleRecovery)
	route("POST /api/v1/recovery/machines/{id}/approve", operator, "Approved a machine at the recovery disc", s.handleRecoveryApprove)
	route("POST /api/v1/recovery/machines/{id}/command", operator, "Sent a command to a machine at the recovery disc", s.handleRecoveryCommand)
	route("DELETE /api/v1/recovery/machines/{id}", operator, "Forgot a machine at the recovery disc", s.handleRecoveryForget)
	route("POST /api/v1/recovery/iso/link", operator, "", s.handleRecoveryLink)
	route("PUT /api/v1/recovery/iso", admin, "Uploaded a recovery disc image", s.handleRecoveryUpload)
	route("GET /api/v1/snapshots/{id}/machine", viewer, "", s.handleSnapshotMachine)
	route("GET /api/v1/reports", viewer, "", s.handleReports)
	route("GET /api/v1/graphs", viewer, "", s.handleGraphs)
	route("GET /api/v1/browse", viewer, "", s.handleBrowseAt)
	route("GET /api/v1/versions", viewer, "", s.handleVersions)
	route("GET /api/v1/large-files", viewer, "", s.handleLargeFiles)
	route("PUT /api/v1/policies/{id}/machines/{agent}", operator, "Switched the backups of a machine on or off", s.handleMachineOff)
	route("POST /api/v1/repo/gc", operator, "Started reclaiming space", s.handleMaintenance(api.JobGC))
	route("POST /api/v1/repo/verify", operator, "Started verifying all data", s.handleMaintenance(api.JobVerify))
	if !s.locked {
		return mux
	}
	// Without the repository key only the pages that ask for it work.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/ca.pem", "/healthz", "/api/v1/setup", "/api/v1/setup/unlock", "/api/v1/login", "/api/v1/logout", "/api/v1/me":
			mux.ServeHTTP(w, r)
		default:
			fail(w, http.StatusServiceUnavailable, "The server is waiting for its repository key. Open its web page to enter it.")
		}
	})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) { reply(w, code, api.Error{Error: msg}) }

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.log.Error("request failed", "err", err)
	fail(w, http.StatusInternalServerError, err.Error())
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return false
	}
	return true
}

// wakeAgent nudges an agent's long poll.
func (s *Server) wakeAgent(id string) {
	s.mu.Lock()
	ch := s.wake[id]
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Server) wakeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ch := range s.wake {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// kickBackground makes the background loop run now.
func (s *Server) kickBackground() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Server) enqueue(j *api.Job) error {
	j.ID, j.Status, j.Created = keys.RandomHex(8), api.StatusQueued, time.Now()
	var spec []byte
	switch {
	case j.Backup != nil:
		spec, _ = json.Marshal(j.Backup)
	case j.Restore != nil:
		spec, _ = json.Marshal(j.Restore)
	}
	_, err := s.db.Exec(`INSERT INTO jobs (id, type, status, agent_id, policy_id, snapshot_id, spec, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.Type, j.Status, j.AgentID, j.PolicyID, j.SnapshotID, string(spec), ms(j.Created))
	if err != nil {
		return err
	}
	if j.AgentID != "" {
		s.wakeAgent(j.AgentID)
	} else {
		s.kickBackground()
	}
	return nil
}

// finish records a job's outcome and frees its agent.
func (s *Server) finish(j *api.Job, status, errMsg string, result any, warnings []string) error {
	var res, warn []byte
	if result != nil {
		res, _ = json.Marshal(result)
	}
	if len(warnings) > 0 {
		if len(warnings) > api.MaxWarnings {
			warnings = warnings[:api.MaxWarnings]
		}
		warn, _ = json.Marshal(warnings)
	}
	_, err := s.db.Exec(`UPDATE jobs SET status = ?, error = ?, result = ?, warnings = ?, snapshot_id = ?, finished = ? WHERE id = ?`,
		status, errMsg, string(res), string(warn), j.SnapshotID, ms(time.Now()), j.ID)
	s.mu.Lock()
	if j.AgentID != "" && s.running[j.AgentID] == j.ID {
		delete(s.running, j.AgentID)
	}
	delete(s.jobData, j.ID)
	s.mu.Unlock()
	s.kickBackground()
	s.alertJob(j, status, errMsg, warnings)
	s.log.Info("job finished", "job", j.ID, "type", j.Type, "status", status, "error", errMsg)
	return err
}
