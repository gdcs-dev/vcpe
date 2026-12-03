package main

// Receivers for what a gateway sends back once XConf's DCM and Telemetry 2.0
// defaults (container/xconf/defaults/dcm-t2-xb10.json) point it here, so the
// development environment keeps it and nothing goes to an operator service:
//
//   - Telemetry 2.0 reports: POST /vcpe/telemetry, the profile's
//     uploadRepository:URL. An XB10's telemetry2_0 posts each report as JSON
//     with its device certificate (:9443). GET /vcpe/telemetry lists the
//     latest reports, newest first.
//   - Log uploads, in the two steps an XB10's uploadRDKBLogs.sh uses with an
//     S3-style repository (the DCM upload repository URL): POST /vcpe/logs/s3
//     with filename=<name>.tgz answers a one-time upload URL, and the gateway
//     PUTs the archive there. The PUT is sent without a client certificate,
//     so the upload URL is on a separate HTTPS listener (:9444) that serves
//     only those one-time URLs. GET /vcpe/logs lists the uploaded archives,
//     GET /vcpe/logs/<name> returns one.
//
// Both keep only the latest files (VCPE_TELEMETRY_KEEP reports, default 200;
// VCPE_LOGS_KEEP archives, default 20) under VCPE_UPLOADS_DIR (default
// /var/lib/vcpe-uploads), which, like the stores, starts empty with the
// container. WEBCONFIG_UPLOAD_TLS_ADDR (default ":9444"; "off" disables it)
// is the upload listener. If it cannot start (no server certificate, port
// taken), POST /vcpe/logs/s3 answers 503 rather than hand out URLs nothing
// serves.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	telemetryPath    = "/vcpe/telemetry"
	logsPath         = "/vcpe/logs"
	logsS3Path       = "/vcpe/logs/s3"
	logsUploadPrefix = "/vcpe/logs/upload/"

	maxTelemetryReport = 4 << 20
	maxLogArchive      = 256 << 20
	uploadURLLifetime  = 15 * time.Minute
)

var safeFileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,200}$`)

type uploads struct {
	dir           string
	telemetryKeep int
	logsKeep      int
	uploadAddr    string // listen address of the upload listener
	uploadPort    string // its port, for the URLs; "" while uploads are off

	mu      sync.Mutex
	seq     int
	pending map[string]pendingUpload // token -> upload
}

type pendingUpload struct {
	name    string
	expires time.Time
}

func newUploadsFromEnv() (*uploads, error) {
	u := &uploads{
		dir:           envOr("VCPE_UPLOADS_DIR", "/var/lib/vcpe-uploads"),
		telemetryKeep: envInt("VCPE_TELEMETRY_KEEP", 200),
		logsKeep:      envInt("VCPE_LOGS_KEEP", 20),
		pending:       map[string]pendingUpload{},
	}
	if addr := envOr("WEBCONFIG_UPLOAD_TLS_ADDR", ":9444"); addr != "off" {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("WEBCONFIG_UPLOAD_TLS_ADDR: %w", err)
		}
		u.uploadAddr, u.uploadPort = addr, port
	}
	for _, sub := range []string{"telemetry", "logs"} {
		if err := os.MkdirAll(filepath.Join(u.dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// handle registers the receivers on the main handler (:9000 and :9443).
func (u *uploads) handle(mux *http.ServeMux) {
	mux.HandleFunc(telemetryPath, u.telemetry)
	mux.HandleFunc(logsS3Path, u.logUploadURL)
	mux.HandleFunc(logsPath, u.listLogs)
	mux.HandleFunc(logsPath+"/", u.getLog)
}

func (u *uploads) telemetry(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxTelemetryReport))
		if err != nil {
			http.Error(w, "report too large", http.StatusRequestEntityTooLarge)
			return
		}
		if !json.Valid(body) {
			http.Error(w, "report is not JSON", http.StatusBadRequest)
			return
		}
		name := u.nextName("report.json")
		if err := os.WriteFile(filepath.Join(u.dir, "telemetry", name), body, 0o644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		u.prune("telemetry", u.telemetryKeep)
		log.WithFields(log.Fields{
			"remote":      r.RemoteAddr,
			"client_cert": clientCertName(r),
			"bytes":       len(body),
			"file":        name,
		}).Info("Telemetry 2.0 report received")
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		limit := 20
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
			limit = n
		}
		names := u.files("telemetry")
		if len(names) > limit {
			names = names[:limit]
		}
		reports := []map[string]any{}
		for _, name := range names {
			data, err := os.ReadFile(filepath.Join(u.dir, "telemetry", name))
			if err != nil {
				continue
			}
			reports = append(reports, map[string]any{"file": name, "report": json.RawMessage(data)})
		}
		writeJSON(w, reports)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// logUploadURL is the first step of an upload: it answers, as text, the URL
// the gateway PUTs the archive to.
func (u *uploads) logUploadURL(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if u.uploadPort == "" {
		http.Error(w, "log uploads are off", http.StatusServiceUnavailable)
		return
	}
	name := filepath.Base(r.FormValue("filename"))
	if !safeFileName.MatchString(name) {
		http.Error(w, "missing or invalid filename", http.StatusBadRequest)
		return
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	key := hex.EncodeToString(token)
	u.mu.Lock()
	now := time.Now()
	for k, p := range u.pending {
		if now.After(p.expires) {
			delete(u.pending, k)
		}
	}
	u.pending[key] = pendingUpload{name: name, expires: now.Add(uploadURLLifetime)}
	u.mu.Unlock()

	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	url := fmt.Sprintf("https://%s/vcpe/logs/upload/%s/%s", net.JoinHostPort(host, u.uploadPort), key, name)
	log.WithFields(log.Fields{"remote": r.RemoteAddr, "client_cert": clientCertName(r), "file": name}).
		Info("log upload requested")
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, url)
}

// storeLog is the second step: the PUT to a one-time upload URL.
func (u *uploads) storeLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, logsUploadPrefix), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	u.mu.Lock()
	p, ok := u.pending[parts[0]]
	if ok {
		delete(u.pending, parts[0])
	}
	u.mu.Unlock()
	if !ok || p.name != parts[1] || time.Now().After(p.expires) {
		http.Error(w, "unknown or expired upload URL", http.StatusForbidden)
		return
	}
	name := u.nextName(p.name)
	path := filepath.Join(u.dir, "logs", name)
	f, err := os.Create(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, maxLogArchive))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	u.prune("logs", u.logsKeep)
	log.WithFields(log.Fields{"remote": r.RemoteAddr, "bytes": n, "file": name}).Info("log archive uploaded")
	w.WriteHeader(http.StatusOK)
}

func (u *uploads) listLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	archives := []map[string]any{}
	for _, name := range u.files("logs") {
		if info, err := os.Stat(filepath.Join(u.dir, "logs", name)); err == nil {
			archives = append(archives, map[string]any{"file": name, "bytes": info.Size()})
		}
	}
	writeJSON(w, archives)
}

func (u *uploads) getLog(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, logsPath+"/")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !safeFileName.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, filepath.Join(u.dir, "logs", name))
}

// startUploadTLS serves the one-time upload URLs over HTTPS without client
// certificates, as an S3 pre-signed URL is: the URL's random key is the
// credential. It binds the listener before returning, so a caller learns
// whether the URLs it hands out will be served. Call it before the main
// listeners start: it may turn uploads off.
func (u *uploads) startUploadTLS(ctx context.Context, cert tls.Certificate) error {
	if u.uploadPort == "" {
		return nil
	}
	ln, err := net.Listen("tcp", u.uploadAddr)
	if err != nil {
		u.disable()
		return fmt.Errorf("HTTPS upload listener: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(logsUploadPrefix, u.storeLog)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
	}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	go func() {
		log.WithField("addr", ln.Addr().String()).Info("serving HTTPS log upload URLs")
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("HTTPS upload listener: %v", err)
		}
	}()
	return nil
}

// disable turns log uploads off: POST /vcpe/logs/s3 answers 503. Only call it
// before the main listeners start.
func (u *uploads) disable() {
	if u.uploadPort != "" {
		log.Warn("log uploads are off: the HTTPS upload listener is not running")
	}
	u.uploadPort = ""
}

// nextName prefixes a received file's name with its arrival time and a
// sequence number that never wraps (zero-padded to 12 digits), so names sort
// by age, also within one second, and never collide.
func (u *uploads) nextName(name string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.seq++
	return fmt.Sprintf("%s-%012d-%s", time.Now().UTC().Format("20060102T150405Z"), u.seq, name)
}

// files lists a directory's files, newest first.
func (u *uploads) files(sub string) []string {
	entries, err := os.ReadDir(filepath.Join(u.dir, sub))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	return names
}

func (u *uploads) prune(sub string, keep int) {
	names := u.files(sub)
	for i := keep; i < len(names); i++ {
		_ = os.Remove(filepath.Join(u.dir, sub, names[i]))
	}
}

func clientCertName(r *http.Request) string {
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		return r.TLS.PeerCertificates[0].Subject.CommonName
	}
	return ""
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}
