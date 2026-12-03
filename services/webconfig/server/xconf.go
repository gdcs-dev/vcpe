package main

// XConf in the same container. The image also runs rdkcentral/xconfwebconfig
// (the XConf data service: firmware, RFC feature control, DCM/log upload and
// Telemetry 2.0 settings) on 127.0.0.1:9001, with its own single-node
// Cassandra (container/xconf/start-xconf.sh). Devices reach both services on
// port 9000, as "webconfig" and "xconfwebconfig": XConf's paths are passed to
// it here, everything else stays with WebConfig. The two path sets do not
// overlap apart from the housekeeping endpoints (/config, /monitor, /version,
// /healthz), which remain WebConfig's; XConf's are on 127.0.0.1:9001.
//
// XConf starts about 35 s after the container (Cassandra, then its data),
// while a gateway started with it asks for its settings sooner, and some of
// its clients do not ask again for minutes or, like the XB10's DCM settings,
// until the next boot. So until XConf first answers, requests wait for it,
// up to WEBCONFIG_XCONF_WAIT (default 20s, below the gateways' 30 s request
// timeouts), before getting 503.

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

// xconfPathPrefixes are the device-facing XConf data service routes.
var xconfPathPrefixes = []string{
	"/xconf/",
	"/estbfirmware/",
	"/featureControl/",
	"/loguploader/",
}

func xconfProxy() (http.Handler, *url.URL) {
	target := strings.TrimSpace(os.Getenv("WEBCONFIG_XCONF_URL"))
	if target == "" {
		target = "http://127.0.0.1:9001"
	}
	u, err := url.Parse(target)
	failIf(err)
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// XConf starts after Cassandra, a minute or so after the container.
		log.WithField("path", r.URL.Path).Warnf("XConf not reachable: %v", err)
		http.Error(w, "XConf is not ready", http.StatusServiceUnavailable)
	}
	return proxy, u
}

// xconfResponseAllowance is the time XConf's own answer may take once the
// startup wait is over; the HTTP server's write deadline must cover both.
const xconfResponseAllowance = 30 * time.Second

// handleXconf routes XConf's paths to it and returns how long a request may
// wait for XConf to start.
func handleXconf(mux *http.ServeMux) time.Duration {
	proxy, target := xconfProxy()
	wait := 20 * time.Second
	if d, err := time.ParseDuration(os.Getenv("WEBCONFIG_XCONF_WAIT")); err == nil && d >= 0 {
		wait = d
	}
	handler := &xconfStartupWait{next: proxy, addr: target.Host, wait: wait}
	for _, prefix := range xconfPathPrefixes {
		mux.Handle(prefix, handler)
	}
	return wait
}

// xconfStartupWait holds requests until XConf accepts connections, once.
type xconfStartupWait struct {
	next  http.Handler
	addr  string
	wait  time.Duration
	ready atomic.Bool
}

func (x *xconfStartupWait) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !x.ready.Load() {
		deadline := time.Now().Add(x.wait)
		for {
			if conn, err := net.DialTimeout("tcp", x.addr, time.Second); err == nil {
				conn.Close()
				x.ready.Store(true)
				break
			}
			if time.Now().After(deadline) || r.Context().Err() != nil {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	x.next.ServeHTTP(w, r)
}
