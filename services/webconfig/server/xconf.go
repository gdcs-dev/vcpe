package main

// XConf in the same container. The image also runs rdkcentral/xconfwebconfig
// (the XConf data service: firmware, RFC feature control, DCM/log upload and
// Telemetry 2.0 settings) on 127.0.0.1:9001, with its own single-node
// Cassandra (container/xconf/start-xconf.sh). Devices reach both services on
// port 9000, as "webconfig" and "xconfwebconfig": XConf's paths are passed to
// it here, everything else stays with WebConfig. The two path sets do not
// overlap apart from the housekeeping endpoints (/config, /monitor, /version,
// /healthz), which remain WebConfig's; XConf's are on 127.0.0.1:9001.

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"

	log "github.com/sirupsen/logrus"
)

// xconfPathPrefixes are the device-facing XConf data service routes.
var xconfPathPrefixes = []string{
	"/xconf/",
	"/estbfirmware/",
	"/featureControl/",
	"/loguploader/",
}

func xconfProxy() http.Handler {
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
	return proxy
}

func handleXconf(mux *http.ServeMux) {
	proxy := xconfProxy()
	for _, prefix := range xconfPathPrefixes {
		mux.Handle(prefix, proxy)
	}
}
