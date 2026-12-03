package main

// HTTPS with client certificates (mTLS) on :9443, next to plain HTTP on
// :9000, for gateways that only fetch over HTTPS with their device
// certificate: an XB10's XConf clients (rfcMgr, telemetry2_0) do. The same
// handler serves both, so WebConfig and XConf's paths are on either port.
//
// The certificates are vCPE's development PKI (scripts/make-dev-pki): the
// server certificate covers webconfig, xconfwebconfig, their .dns.podman forms
// and localhost; clients must present a certificate from the same dev CA, as
// a gateway presents its xPKI certificate to the real XConf.
//
// startTLS must run before the main listeners: when it fails, or the upload
// listener cannot start, log uploads are turned off (uploads.go).
//
// Settings (environment): WEBCONFIG_TLS_ADDR (default ":9443"; "off" disables
// it), WEBCONFIG_TLS_DIR (default /etc/webconfig/tls: ca.crt, server.crt,
// server.key).

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

func startTLS(ctx context.Context, handler http.Handler, up *uploads) error {
	addr := strings.TrimSpace(os.Getenv("WEBCONFIG_TLS_ADDR"))
	if addr == "" {
		addr = ":9443"
	}
	if addr == "off" {
		// The upload listener needs the server certificate too.
		up.disable()
		return nil
	}
	dir := strings.TrimSpace(os.Getenv("WEBCONFIG_TLS_DIR"))
	if dir == "" {
		dir = "/etc/webconfig/tls"
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return fmt.Errorf("TLS client CA: %w", err)
	}
	clientCAs := x509.NewCertPool()
	if !clientCAs.AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("TLS client CA: no certificate in %s", filepath.Join(dir, "ca.crt"))
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		return fmt.Errorf("TLS server certificate: %w", err)
	}
	if err := up.startUploadTLS(ctx, cert); err != nil {
		log.Errorf("%v; log uploads are off", err)
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           logClientCert(handler),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
			ClientCAs:    clientCAs,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		},
	}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	go func() {
		log.WithField("addr", addr).Info("serving HTTPS with client certificates")
		if err := srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("HTTPS listener: %v", err)
		}
	}()
	return nil
}

// logClientCert logs the client certificate behind each XConf request, so a
// gateway's mTLS use can be seen in the logs.
func logClientCert(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			for _, prefix := range xconfPathPrefixes {
				if strings.HasPrefix(r.URL.Path, prefix) {
					log.WithFields(log.Fields{
						"path":        r.URL.Path,
						"remote":      r.RemoteAddr,
						"client_cert": r.TLS.PeerCertificates[0].Subject.CommonName,
					}).Info("XConf request over mTLS")
					break
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
