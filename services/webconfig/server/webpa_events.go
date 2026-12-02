package main

// Subdoc state from the devices' own reports. A gateway's webcfg client
// reports each subdoc's result as a WebPA event
// (event:subdoc-report/<subdoc>/mac:<mac>/status or .../ack, and
// event:rootdoc-report/... for a whole sync). Upstream WebConfig reads those
// from Kafka (kafka/consumer.go handleNotification) and updates the stored
// state with db.UpdateDocumentState. vCPE has no Kafka, but its webpa service
// delivers the same events through caduceus webhooks, so this server
// registers a webhook with argus and passes each event to the same function.
//
// Settings (environment, all optional; the defaults match vCPE's webpa):
//   WEBCONFIG_ARGUS_URL         http://argus:6600
//   WEBCONFIG_ARGUS_BASIC_AUTH  dXNlcjpwYXNz (user:pass, webpa's dev argus)
//   WEBCONFIG_WEBHOOK_URL       http://webconfig:9000/vcpe/webpa-events
//   WEBCONFIG_WEBHOOK_SECRET    vcpe-dev-webconfig-webhook
// Without a reachable argus (no webpa in the deployment) registration keeps
// retrying in the background and nothing else changes.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rdkcentral/webconfig/common"
	"github.com/rdkcentral/webconfig/db"
	log "github.com/sirupsen/logrus"
)

const (
	webpaEventsPath      = "/vcpe/webpa-events"
	webpaEventsRegex     = "(subdoc|rootdoc)-report/"
	maxWebpaEventBytes   = 1 << 20
	webhookDuration      = 12 * time.Hour
	webhookLifetime      = 30 * 24 * time.Hour
	webhookRefresh       = 6 * time.Hour
	maxRegistrationDelay = 30 * time.Second
)

type webpaEventsConfig struct {
	argusURL       string
	argusBasicAuth string
	webhookURL     string
	webhookSecret  string
}

func webpaEventsConfigFromEnv() webpaEventsConfig {
	env := func(name, fallback string) string {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
		return fallback
	}
	return webpaEventsConfig{
		argusURL:       strings.TrimRight(env("WEBCONFIG_ARGUS_URL", "http://argus:6600"), "/"),
		argusBasicAuth: env("WEBCONFIG_ARGUS_BASIC_AUTH", "dXNlcjpwYXNz"),
		webhookURL:     env("WEBCONFIG_WEBHOOK_URL", "http://webconfig:9000"+webpaEventsPath),
		webhookSecret:  env("WEBCONFIG_WEBHOOK_SECRET", "vcpe-dev-webconfig-webhook"),
	}
}

// webpaEvents is the caduceus webhook: it checks the signature and passes
// each subdoc/rootdoc report to upstream's state update.
type webpaEvents struct {
	client db.DatabaseClient
	secret []byte
	mu     sync.Mutex // one state update at a time; reports arrive in bursts
}

func (h *webpaEvents) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebpaEventBytes+1))
	if err != nil || len(body) > maxWebpaEventBytes {
		http.Error(w, "unreadable or oversized body", http.StatusBadRequest)
		return
	}
	if !validSignature(h.secret, body, r.Header.Get("X-Webpa-Signature")) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	event := strings.TrimPrefix(r.Header.Get("X-Webpa-Event"), "event:")
	fields := log.Fields{"event": event}
	var m common.EventMessage
	if err := json.Unmarshal(body, &m); err != nil {
		http.Error(w, "payload is not a WebConfig event", http.StatusBadRequest)
		return
	}
	cpeMac, err := m.Validate(true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The device that sent the event (caduceus's WRP metadata) must be the
	// one the report is about, as upstream requires of the Kafka key.
	if sender := senderMac(r.Header); sender != cpeMac {
		log.WithFields(fields).Warnf("webpa event about %s from %q ignored", cpeMac, sender)
		http.Error(w, "device_id does not match the sender", http.StatusForbidden)
		return
	}
	fields["cpe_mac"] = cpeMac
	if m.ErrorDetails != nil && *m.ErrorDetails == "max_retry_reached" {
		w.WriteHeader(http.StatusOK)
		return
	}

	h.mu.Lock()
	updated, err := db.UpdateDocumentState(h.client, cpeMac, &m, fields)
	h.mu.Unlock()
	switch {
	case errors.Is(err, common.ErrPending):
		// an ack: the device is still applying the subdoc
	case err != nil:
		// Logged, not retried: caduceus would only deliver the same report again.
		log.WithFields(fields).Errorf("updating WebConfig state from %s: %v", m.EventName(), err)
	default:
		log.WithFields(fields).WithField("subdocs", updated).Infof("WebConfig state updated from %s", m.EventName())
	}
	w.WriteHeader(http.StatusOK)
}

func validSignature(secret, body []byte, sig string) bool {
	if !strings.HasPrefix(sig, "sha1=") {
		return false
	}
	mac := hmac.New(sha1.New, secret)
	mac.Write(body)
	return hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(strings.TrimPrefix(sig, "sha1=")))
}

// senderMac is the bare upper-case MAC of the device caduceus says sent the
// event: X-Webpa-Device-Name, or the WRP source ("mac:<hex>/<service>").
func senderMac(h http.Header) string {
	for _, name := range []string{"X-Webpa-Device-Name", "X-Xmidt-Source", "X-Midt-Source"} {
		v := h.Get(name)
		if v == "" {
			continue
		}
		if i := strings.Index(v, "/"); i > 0 {
			v = v[:i]
		}
		return strings.ToUpper(strings.TrimPrefix(strings.ToLower(v), "mac:"))
	}
	return ""
}

// registerWebpaWebhook stores the webhook in argus the way xmidt-org/ancla
// does (item id = sha256 of the URL, data = the internal webhook, ttl to its
// expiry) and refreshes it before caduceus lets it lapse.
func registerWebpaWebhook(ctx context.Context, cfg webpaEventsConfig) {
	delay := time.Second
	failures := 0
	for {
		err := putWebhook(ctx, cfg)
		if err == nil {
			log.WithField("webhook_url", cfg.webhookURL).Info("WebConfig webhook registered with argus")
			failures, delay = 0, time.Second
			select {
			case <-ctx.Done():
				return
			case <-time.After(webhookRefresh):
			}
			continue
		}
		failures++
		if failures == 1 || failures%10 == 0 {
			log.WithField("attempt", failures).Warnf("registering the WebConfig webhook with argus: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay *= 2; delay > maxRegistrationDelay {
			delay = maxRegistrationDelay
		}
	}
}

func putWebhook(ctx context.Context, cfg webpaEventsConfig) error {
	until := time.Now().Add(webhookLifetime)
	item := map[string]any{
		"id": fmt.Sprintf("%x", sha256.Sum256([]byte(cfg.webhookURL))),
		"data": map[string]any{
			"PartnerIDs": nil,
			"Webhook": map[string]any{
				"registered_from_address": "",
				"config": map[string]any{
					"url":          cfg.webhookURL,
					"content_type": "application/json",
					"secret":       cfg.webhookSecret,
				},
				"failure_url": "",
				"events":      []string{webpaEventsRegex},
				"matcher":     map[string]any{"device_id": []string{".*"}},
				"duration":    int64(webhookDuration),
				"until":       until,
			},
		},
		"ttl": int64(time.Until(until).Seconds()),
	}
	body, err := json.Marshal(item)
	if err != nil {
		return err
	}
	url := cfg.argusURL + "/api/v1/store/webhooks/" + item["id"].(string)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	auth := cfg.argusBasicAuth
	if !strings.HasPrefix(auth, "Basic ") {
		auth = "Basic " + auth
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("argus answered %s", resp.Status)
	}
	return nil
}
