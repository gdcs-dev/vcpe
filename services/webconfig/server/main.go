// Command webconfig is the vCPE development WebConfig server: the pinned
// upstream rdkcentral/webconfig server (router, handlers, SQLite store) with
// two additions:
//
//   - The first time a device asks for its configuration
//     (GET /api/v1/device/{mac}/config) and the store has no subdocs for it,
//     the development fixture (fixture.json: privatessid, homessid, lan, wan
//     and other subdocs a real gateway receives) is stored for that device, so
//     any gateway gets the fixture without being configured here. Subdocs
//     stored for a device before its first request are left alone.
//   - The devices' subdoc status reports, which reach vCPE's webpa as WebPA
//     events, come back through a caduceus webhook (POST /vcpe/webpa-events)
//     and update each subdoc's state, as upstream does from Kafka
//     (webpa_events.go).
//
// The container also runs the XConf data service, reached through this
// server's port (xconf.go), serves both over HTTPS with client certificates
// on :9443 (tls.go), and receives the Telemetry 2.0 reports and log uploads
// XConf's defaults send gateways to (uploads.go).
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
)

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

	fixture, err := loadFixture()
	failIf(err)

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

	events := webpaEventsConfigFromEnv()
	mux := http.NewServeMux()
	mux.Handle(webpaEventsPath, &webpaEvents{client: server.DatabaseClient, secret: []byte(events.webhookSecret)})
	mux.Handle("/", &fixtureSeeder{
		client:  server.DatabaseClient,
		fixture: fixture,
		next:    server.GetRouter(false),
		seen:    map[string]bool{},
	})
	xconfWait := handleXconf(mux)
	// Upstream sets the :9000 server's WriteTimeout from
	// webconfig.server.write_timeout_in_secs. Its deadline starts when a
	// request arrives, so it must outlast the XConf startup wait plus XConf's
	// answer, or a held request's response is dropped.
	if minimum := xconfWait + xconfResponseAllowance; server.WriteTimeout > 0 && server.WriteTimeout < minimum {
		log.WithFields(log.Fields{"configured": server.WriteTimeout.String(), "now": minimum.String()}).
			Info("HTTP write timeout raised to cover the XConf startup wait")
		server.WriteTimeout = minimum
	}
	up, err := newUploadsFromEnv()
	failIf(err)
	up.handle(mux)
	server.Handler = mux

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go registerWebpaWebhook(ctx, events)
	go func() {
		<-ctx.Done()
		_ = server.Shutdown(context.Background())
	}()
	if err := startTLS(ctx, mux, up); err != nil {
		// The upload URLs are on HTTPS too: don't hand out ones nothing serves.
		up.disable()
		log.Errorf("HTTPS not started: %v", err)
	}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		failIf(err)
	}
}

var deviceConfigPath = regexp.MustCompile(`^/api/v1/device/([^/]+)/config$`)

// fixtureSeeder stores the development fixture for a device before the
// upstream router handles its first configuration request.
type fixtureSeeder struct {
	client  db.DatabaseClient
	fixture []fixtureSubdoc
	next    http.Handler
	mu      sync.Mutex
	seen    map[string]bool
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
		if err := seedFixture(s.client, mac, s.fixture); err != nil {
			return err
		}
		log.WithField("device", mac).Info("stored the WebConfig development fixture")
	}
	s.seen[mac] = true
	return nil
}

func seedFixture(client db.DatabaseClient, mac string, fixture []fixtureSubdoc) error {
	for _, subdoc := range fixture {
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

func failIf(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
