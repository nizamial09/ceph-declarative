// Package discovery is the single read-only source of truth for which Ceph clusters exist
// locally, so apply, plan, and status treat a cephdecl-created cluster and an externally
// bootstrapped one (cephadm, cephadm-ansible, ...) identically. It uses pure Go filesystem
// reads only — it never shells out to cephadm — so it is fully unit-testable offline with
// t.TempDir(). All root paths are injectable (defaulting to /etc/ceph, /var/lib/ceph, and the
// cephdecl state root).
package discovery

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/runstate"
)

const (
	defaultEtcCephDir    = "/etc/ceph"
	defaultVarLibCephDir = "/var/lib/ceph"
	cephConfFileName     = "ceph.conf"
	adminKeyringFileName = "ceph.client.admin.keyring"
	clusterConfigName    = "config"
	clusterKeyringName   = "keyring"
)

// DiscoveredCluster describes one locally known cluster and how to connect to it read-only.
type DiscoveredCluster struct {
	// FSID is the normalized (lowercase) cluster FSID.
	FSID string
	// HasRunState reports whether cephdecl already has run state (state.json) for this cluster.
	HasRunState bool
	// ConfigPath and KeyringPath are the resolved librados connection paths (see ResolveConnection).
	ConfigPath  string
	KeyringPath string
}

// Options carries the injectable filesystem roots discovery reads. Empty fields fall back to the
// standard host defaults.
type Options struct {
	EtcCephDir    string
	VarLibCephDir string
	StateDir      string
}

func (o Options) etcCephDir() string {
	if o.EtcCephDir != "" {
		return o.EtcCephDir
	}
	return defaultEtcCephDir
}

func (o Options) varLibCephDir() string {
	if o.VarLibCephDir != "" {
		return o.VarLibCephDir
	}
	return defaultVarLibCephDir
}

func (o Options) stateDir() string {
	if o.StateDir != "" {
		return o.StateDir
	}
	return runstate.DefaultRoot
}

// Discover returns every locally known cluster, deduplicated by normalized FSID and sorted, by
// reading three read-only sources: the cephdecl state directory (runs with a state.json), the
// standard cephadm host directories under /var/lib/ceph/<fsid>, and the fsid declared in
// /etc/ceph/ceph.conf. Each result carries its resolved config/keyring connection paths.
func Discover(opts Options) ([]DiscoveredCluster, error) {
	byFSID := make(map[string]*DiscoveredCluster)
	ensure := func(fsid string) *DiscoveredCluster {
		cluster, found := byFSID[fsid]
		if !found {
			cluster = &DiscoveredCluster{FSID: fsid}
			byFSID[fsid] = cluster
		}
		return cluster
	}

	runStateFSIDs, err := stateDirFSIDs(opts.stateDir())
	if err != nil {
		return nil, err
	}
	for _, fsid := range runStateFSIDs {
		ensure(fsid).HasRunState = true
	}

	dataDirFSIDs, err := cephDataDirFSIDs(opts.varLibCephDir())
	if err != nil {
		return nil, err
	}
	for _, fsid := range dataDirFSIDs {
		ensure(fsid)
	}

	etcConfFSID, etcConfExists, err := cephConfFSID(filepath.Join(opts.etcCephDir(), cephConfFileName))
	if err != nil {
		return nil, err
	}
	if etcConfExists && etcConfFSID != "" {
		ensure(etcConfFSID)
	}

	clusters := make([]DiscoveredCluster, 0, len(byFSID))
	for _, cluster := range byFSID {
		cluster.ConfigPath, cluster.KeyringPath = resolveConnection(cluster.FSID, opts, etcConfFSID, etcConfExists)
		clusters = append(clusters, *cluster)
	}
	sort.Slice(clusters, func(i, j int) bool { return clusters[i].FSID < clusters[j].FSID })
	return clusters, nil
}

// FSIDs projects the normalized FSIDs out of a discovery result, preserving its sorted order.
func FSIDs(clusters []DiscoveredCluster) []string {
	fsids := make([]string, len(clusters))
	for i, cluster := range clusters {
		fsids[i] = cluster.FSID
	}
	return fsids
}

// ResolveConnection resolves the librados config and admin keyring paths for a target FSID:
// it prefers /etc/ceph/ceph.conf (+ /etc/ceph/ceph.client.admin.keyring) when that file exists and
// either matches the target FSID or declares none, and otherwise falls back to
// /var/lib/ceph/<fsid>/config (+ its keyring if present). An empty return means "let librados use
// its own default", which the caller passes straight through.
func ResolveConnection(fsid string, opts Options) (configPath, keyringPath string) {
	normalized := manifest.NormalizeFSID(fsid)
	etcConfFSID, etcConfExists, _ := cephConfFSID(filepath.Join(opts.etcCephDir(), cephConfFileName))
	return resolveConnection(normalized, opts, etcConfFSID, etcConfExists)
}

func resolveConnection(fsid string, opts Options, etcConfFSID string, etcConfExists bool) (string, string) {
	etcConf := filepath.Join(opts.etcCephDir(), cephConfFileName)
	etcKeyring := filepath.Join(opts.etcCephDir(), adminKeyringFileName)

	if etcConfExists && (etcConfFSID == "" || etcConfFSID == fsid) {
		if fileExists(etcKeyring) {
			return etcConf, etcKeyring
		}
		return etcConf, varLibKeyring(opts, fsid)
	}

	varConf := filepath.Join(opts.varLibCephDir(), fsid, clusterConfigName)
	config := ""
	if fileExists(varConf) {
		config = varConf
	}
	return config, varLibKeyring(opts, fsid)
}

func varLibKeyring(opts Options, fsid string) string {
	keyring := filepath.Join(opts.varLibCephDir(), fsid, clusterKeyringName)
	if fileExists(keyring) {
		return keyring
	}
	return ""
}

// CephDataDirFSIDs returns the sorted FSIDs of clusters present under a /var/lib/ceph-style
// directory. It is the narrow var-only entry point used by the bootstrap existence guard, sharing
// the same scan (UUID-named, non-empty cluster directories) as the full Discover.
func CephDataDirFSIDs(varLibCephDir string) ([]string, error) {
	if varLibCephDir == "" {
		varLibCephDir = defaultVarLibCephDir
	}
	fsids, err := cephDataDirFSIDs(varLibCephDir)
	if err != nil {
		return nil, err
	}
	sort.Strings(fsids)
	return fsids, nil
}

// stateDirFSIDs returns the normalized FSIDs of cephdecl runs that have a state.json.
func stateDirFSIDs(stateDir string) ([]string, error) {
	runsDir := filepath.Join(stateDir, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var fsids []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		normalized, err := manifest.ValidateUUID(entry.Name())
		if err != nil {
			continue
		}
		if fileExists(runstate.NewLayout(stateDir, entry.Name()).StatePath()) {
			fsids = append(fsids, normalized)
		}
	}
	return fsids, nil
}

// cephDataDirFSIDs returns the normalized FSIDs of UUID-named, non-empty cluster directories under
// a /var/lib/ceph-style directory. Non-UUID directories (crash, tmp, bootstrap-osd, mon, ...) and
// empty leftover directories (no daemon directories or config files) are ignored.
func cephDataDirFSIDs(varLibCephDir string) ([]string, error) {
	entries, err := os.ReadDir(varLibCephDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var fsids []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		normalized, err := manifest.ValidateUUID(entry.Name())
		if err != nil {
			continue
		}
		if hasClusterContent(filepath.Join(varLibCephDir, entry.Name())) {
			fsids = append(fsids, normalized)
		}
	}
	return fsids, nil
}

// hasClusterContent reports whether a /var/lib/ceph/<fsid> directory holds real cluster content —
// at least one daemon directory (mon.*, osd.*, ...) or a config/keyring file — rather than being an
// empty leftover.
func hasClusterContent(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return true
		}
		if entry.Name() == clusterConfigName || entry.Name() == clusterKeyringName {
			return true
		}
	}
	return false
}

// cephConfFSID parses the fsid from a ceph.conf, honoring only the [global] section or the
// top-level lines before any section header, and tolerating whitespace and #/; comments. It
// returns (fsid, exists, err): a missing file is (", false, nil).
func cephConfFSID(path string) (string, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	defer file.Close()

	section := ""
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := stripConfComment(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if section != "" && section != "global" {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || strings.ToLower(strings.TrimSpace(key)) != "fsid" {
			continue
		}
		if normalized, err := manifest.ValidateUUID(value); err == nil {
			return normalized, true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", true, err
	}
	return "", true, nil
}

// stripConfComment removes a trailing # or ; comment and surrounding whitespace from a config line.
func stripConfComment(line string) string {
	if index := strings.IndexAny(line, "#;"); index >= 0 {
		line = line[:index]
	}
	return strings.TrimSpace(line)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
