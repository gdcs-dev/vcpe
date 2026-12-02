// Command webconfig is the vCPE development WebConfig server: the pinned
// upstream rdkcentral/webconfig server (router, handlers, SQLite store) with
// one addition. The first time a device asks for its configuration
// (GET /api/v1/device/{mac}/config) and the store has no subdocs for it, the
// development fixture (privatessid, otelagent) is stored for that device, so
// any gateway gets the fixture without being configured here. Subdocs stored
// for a device before its first request are left alone.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"github.com/rdkcentral/webconfig/common"
	"github.com/rdkcentral/webconfig/db"
	"github.com/rdkcentral/webconfig/db/sqlite"
	wchttp "github.com/rdkcentral/webconfig/http"
	"github.com/rdkcentral/webconfig/util"
	log "github.com/sirupsen/logrus"
	"github.com/vmihailenco/msgpack"
)

// Fixture agent.yaml delivered as the seeded "otelagent" subdoc. Structurally
// valid per otelagent-webconfig-bridge's validate.c (node.client_id non-empty,
// node.otlp.endpoint starting with "http", node.otlp.bearer_credential_path
// starting with "/", collectors a sequence).
const otelAgentYAMLFixture = `node:
  client_id: vcpe-gateway
  topic_prefix: rdk
  server_url: http://127.0.0.1:4318
  otlp:
    endpoint: http://127.0.0.1:4318/v1/metrics
    bearer_credential_path: /run/rdk-otel/agent-token
collectors:
  - topic: mem_info
    source: {kind: file, path: /proc/meminfo}
    parser: kv_colon
    kb_to_bytes: true
`

func main() {
	configFile := flag.String("f", "/etc/webconfig/webconfig.conf", "WebConfig HOCON file")
	flag.Parse()

	serverConfig, err := common.NewServerConfig(*configFile)
	failIf(err)

	// The upstream server leaves schema creation to the operator; the
	// container starts from an empty SQLite file every time.
	schemaClient, err := sqlite.NewSqliteClient(serverConfig.Config, false)
	failIf(err)
	failIf(schemaClient.SetUp())
	failIf(schemaClient.SyncSchema())

	server := wchttp.NewWebconfigServer(serverConfig, false)
	defer server.Stop()

	log.SetOutput(os.Stdout)
	log.SetFormatter(&log.JSONFormatter{
		TimestampFormat: common.LoggingTimeFormat,
		FieldMap:        log.FieldMap{log.FieldKeyTime: "timestamp", log.FieldKeyMsg: "message"},
	})
	if level, err := log.ParseLevel(server.GetString("webconfig.log.level")); err == nil {
		log.SetLevel(level)
	}

	server.Handler = &fixtureSeeder{
		client: server.DatabaseClient,
		next:   server.GetRouter(false),
		seen:   map[string]bool{},
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		_ = server.Shutdown(context.Background())
	}()
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		failIf(err)
	}
}

var deviceConfigPath = regexp.MustCompile(`^/api/v1/device/([^/]+)/config$`)

// fixtureSeeder stores the development fixture for a device before the
// upstream router handles its first configuration request.
type fixtureSeeder struct {
	client db.DatabaseClient
	next   http.Handler
	mu     sync.Mutex
	seen   map[string]bool
}

func (s *fixtureSeeder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if m := deviceConfigPath.FindStringSubmatch(r.URL.Path); r.Method == http.MethodGet && m != nil {
		if err := s.ensureFixture(m[1]); err != nil {
			log.WithField("device", m[1]).Errorf("seeding WebConfig fixture: %v", err)
		}
		// A device's first sync after boot sends If-None-Match NONE-REBOOT
		// (NONE after a factory reset). Upstream treats both as a factory
		// reset: with no upstream connector it deletes the device's subdocs
		// and answers 404, so the fixture would never reach it. There is no
		// cloud to restore from here, so serve what is stored instead.
		if inm := r.Header.Get(common.HeaderIfNoneMatch); inm == "NONE" || inm == "NONE-REBOOT" {
			r.Header.Del(common.HeaderIfNoneMatch)
		}
	}
	s.next.ServeHTTP(w, r)
}

// ensureFixture seeds the fixture under the key the upstream handler looks the
// device up by (the path's {mac}, upper-cased: 02446BC1B416 for a device,
// 02:00:00:00:00:01 for a client that writes colons). Anything that is not a
// MAC, with or without separators, is left to the upstream handler.
func (s *fixtureSeeder) ensureFixture(pathMAC string) error {
	mac := strings.ToUpper(pathMAC)
	if !util.ValidateMac(strings.NewReplacer(":", "", "-", "").Replace(mac)) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[mac] {
		return nil
	}
	document, err := s.client.GetDocument(mac)
	if err != nil && !s.client.IsDbNotFound(err) {
		return err
	}
	if document == nil || document.Length() == 0 {
		if err := seedFixture(s.client, mac); err != nil {
			return err
		}
		log.WithField("device", mac).Info("stored the WebConfig development fixture")
	}
	s.seen[mac] = true
	return nil
}

func seedFixture(client db.DatabaseClient, mac string) error {
	privateWiFi, err := fixturePayload()
	if err != nil {
		return err
	}
	otelAgent, err := otelAgentFixturePayload()
	if err != nil {
		return err
	}
	for _, subdoc := range []struct {
		name    string
		payload []byte
	}{{"privatessid", privateWiFi}, {"otelagent", otelAgent}} {
		version := util.GetMurmur3Hash(subdoc.payload)
		state := common.PendingDownload
		updatedTime := 0
		document := common.NewSubDocument(subdoc.payload, &version, &state, &updatedTime, nil, nil)
		if err := client.SetSubDocument(mac, subdoc.name, document); err != nil {
			return err
		}
	}
	fullDocument, err := client.GetDocument(mac)
	if err != nil {
		return err
	}
	return client.SetRootDocumentVersion(mac, db.HashRootVersion(fullDocument.VersionMap()))
}

func fixturePayload() ([]byte, error) {
	privateWiFi, err := msgpack.Marshal(privateWiFiFixture())
	if err != nil {
		return nil, err
	}
	// Device.WiFi.Private is a blob (dataType 12). The device's webcfg
	// rejects an entry without a dataType ("Invalid 'blob' object"), and
	// TR181Str (0) is dropped by the field's omitempty tag.
	return msgpack.Marshal(common.TR181Output{Parameters: []common.TR181Entry{{
		Name:     common.TR181NamePrivatessid,
		Value:    string(privateWiFi),
		DataType: common.TR181Blob,
	}}})
}

// privateWiFiFixture is a complete privatessid document for a tri-band
// gateway (XB10). OneWifi applies the document to every private VAP and fails
// all of it if any band lacks its private_ssid_<band> (SSID, Enable,
// SSIDAdvertisementEnabled) or private_security_<band> (Passphrase of 8-63
// characters, EncryptionMethod, ModeEnabled). WPA3 modes need AES; 6 GHz
// allows WPA3-Personal only.
func privateWiFiFixture() common.EmbeddedPrivateWifi {
	ssid := func() *common.EmbeddedSsid {
		return &common.EmbeddedSsid{Ssid: "vcpe-private", Enable: true, Broadcast: true}
	}
	security := func(mode string) *common.EmbeddedSecurity {
		return &common.EmbeddedSecurity{
			Passphrase: "vcpe-development-only",
			Encryption: "AES",
			Mode:       mode,
		}
	}
	return common.EmbeddedPrivateWifi{
		Ssid2g:     ssid(),
		Ssid5g:     ssid(),
		Ssid6g:     ssid(),
		Security2g: security("WPA3-Personal-Transition"),
		Security5g: security("WPA3-Personal-Transition"),
		Security6g: security("WPA3-Personal"),
	}
}

// otelAgentFixturePayload builds the wire format the on-device webconfig
// client's isRbusListener/blob path expects: an inner {"agent_yaml": "..."}
// map delivered as a WDMP_BLOB-typed TR181 parameter named "otelagent".
func otelAgentFixturePayload() ([]byte, error) {
	inner, err := msgpack.Marshal(map[string]string{"agent_yaml": otelAgentYAMLFixture})
	if err != nil {
		return nil, err
	}
	return msgpack.Marshal(common.TR181Output{Parameters: []common.TR181Entry{{
		Name:     "otelagent",
		Value:    string(inner),
		DataType: common.TR181Blob,
	}}})
}

func failIf(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}