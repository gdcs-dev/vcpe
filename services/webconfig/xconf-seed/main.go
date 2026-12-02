// Command vcpe-xconf-seed stores vCPE's default XConf data before the XConf
// data service starts (container/xconf/start-xconf.sh).
//
// Each *.json file in the defaults directory maps XConf table names to the
// entries to store, in XConf's own JSON (the types its tables hold):
//
//	{
//	  "XconfFeature":        [ {"id": "...", "name": "...", ...}, ... ],
//	  "FeatureControlRule2": [ {"id": "...", "rule": {...}, ...}, ... ]
//	}
//
// Every entry is decoded into its table's type and written with the same DAO
// XConf uses (db.GetCachedSimpleDao), keyed by its "id", so encoding and
// compression are XConf's. Keys starting with "_" (notes) are ignored.
//
// It is built in XConf's module, against the pinned revision.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rdkcentral/xconfwebconfig/common"
	"github.com/rdkcentral/xconfwebconfig/dataapi"
	"github.com/rdkcentral/xconfwebconfig/db"
	xhttp "github.com/rdkcentral/xconfwebconfig/http"
	log "github.com/sirupsen/logrus"
)

func main() {
	configFile := flag.String("f", "/etc/xconf/xconfwebconfig.conf", "XConf config file")
	dir := flag.String("d", "/etc/xconf/defaults", "directory of default data (*.json)")
	flag.Parse()
	log.SetOutput(os.Stderr)
	log.SetLevel(log.WarnLevel)

	files, err := filepath.Glob(filepath.Join(*dir, "*.json"))
	failIf(err)
	sort.Strings(files)
	if len(files) == 0 {
		fmt.Println("vcpe-xconf-seed: no default data")
		return
	}

	sc, err := common.NewServerConfig(*configFile)
	failIf(err)
	server := xhttp.NewXconfServer(sc, false, nil)
	// Registers XConf's tables and creates its cache manager, as at startup.
	dataapi.XconfSetup(server, server.GetRouter(false))

	for _, file := range files {
		counts, err := seedFile(file)
		failIf(err)
		fmt.Printf("vcpe-xconf-seed: %s: %s\n", filepath.Base(file), counts)
	}
}

func seedFile(file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var tables map[string]json.RawMessage
	if err := json.Unmarshal(data, &tables); err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	names := make([]string, 0, len(tables))
	for name := range tables {
		if !strings.HasPrefix(name, "_") {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	var counts []string
	for _, table := range names {
		info, err := db.GetTableInfo(table)
		if err != nil {
			return "", fmt.Errorf("%s: table %s: %w", file, table, err)
		}
		var entries []json.RawMessage
		if err := json.Unmarshal(tables[table], &entries); err != nil {
			return "", fmt.Errorf("%s: table %s is not a list: %w", file, table, err)
		}
		for i, raw := range entries {
			var key struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &key); err != nil || key.ID == "" {
				return "", fmt.Errorf("%s: %s[%d] has no id", file, table, i)
			}
			entity := info.ConstructorFunc()
			if err := json.Unmarshal(raw, entity); err != nil {
				return "", fmt.Errorf("%s: %s[%d] (%s): %w", file, table, i, key.ID, err)
			}
			if err := db.GetCachedSimpleDao().SetOne(table, key.ID, entity); err != nil {
				return "", fmt.Errorf("%s: storing %s[%d] (%s): %w", file, table, i, key.ID, err)
			}
		}
		counts = append(counts, fmt.Sprintf("%d %s", len(entries), table))
	}
	return strings.Join(counts, ", "), nil
}

func failIf(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "vcpe-xconf-seed:", err)
		os.Exit(1)
	}
}
