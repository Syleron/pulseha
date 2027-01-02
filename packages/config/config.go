// PulseHA - HA Cluster Daemon
// Copyright (C) 2017-2021  Andrew Zak <andrew@linux.com>
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published
// by the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"

	"github.com/google/uuid"

	log "github.com/charmbracelet/log"
	"github.com/syleron/pulseha/packages/jsonHelper"
	"github.com/syleron/pulseha/packages/pulselock"
	"github.com/syleron/pulseha/packages/utils"
)

var (
	CONFIG_DIR      = ""
	CONFIG_LOCATION = ""
	CLI_SOCKET_PATH = ""
)

func init() {
	// Try production directory first
	if os.Getenv("PULSEHA_DEV") != "true" {
		if err := os.MkdirAll("/etc/pulseha", 0755); err == nil {
			CONFIG_DIR = "/etc/pulseha"
			CONFIG_LOCATION = filepath.Join(CONFIG_DIR, "config.json")
			CLI_SOCKET_PATH = "/var/run/pulseha/pulseha.sock"
			return
		}
	}

	// Fall back to user's home directory
	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Fatal("Failed to get user home directory", "error", err)
	}

	CONFIG_DIR = filepath.Join(homeDir, ".pulseha")
	CONFIG_LOCATION = filepath.Join(CONFIG_DIR, "config.json")
	CLI_SOCKET_PATH = filepath.Join(CONFIG_DIR, "pulseha.sock")

	// Create user directory
	if err := os.MkdirAll(CONFIG_DIR, 0755); err != nil {
		log.Fatal("Failed to create config directory in home directory", "error", err)
	}

	log.Warn("Using user-local config directory", "path", CONFIG_DIR)
}

type Config struct {
	Pulse   Local                  `json:"pulseha"`
	Groups  map[string][]string    `json:"floating_ip_groups"`
	Nodes   map[string]*Node       `json:"nodes"`
	Plugins map[string]interface{} `json:"plugins"`
	// Removed lists the nodes removed from the cluster, latest last. A config that only
	// lacks a node says nothing: its sender may not have heard of the join yet, so
	// receivers keep the node. Listed here, they drop it, and the node itself leaves.
	//
	// Not part of the fingerprint: a build without the field drops it from what it sends.
	Removed []RemovedNode `json:"removed_nodes,omitempty"`
	// RecentChanges says when each group, floating IP and assignment was last changed, so that
	// a node taking over another's config can tell which of the two knows more about it. Nil in
	// a config that no build with the field has published.
	//
	// Not part of the fingerprint, for the same reason.
	RecentChanges *RecentChanges `json:"recent_changes,omitempty"`
	// Stamp is the cluster config version this content was written at: the
	// server's Lamport clock over the config, persisted beside the content it
	// describes so a restarted daemon resumes the clock instead of restarting it
	// (docs/TEST-PLAN.md #123).
	//
	// It is metadata about the content rather than configuration, and three
	// things follow from that. It is excluded from the fingerprint two nodes
	// compare to detect divergence. It is never adopted from the file by a
	// running daemon -- the server's in-memory stamp is the truth while the
	// daemon runs, and this field is only what that stamp was last written as. And
	// `omitzero` keeps a config that has never been stamped byte-identical to one
	// written before the field existed, which is what a rolling upgrade needs.
	//
	// The stamp used to be in-memory only, on the reasoning that the appliance
	// rewrites config.json out from under the daemon (#3) and a number on disk
	// would be wrong exactly then. What the in-memory-only stamp cost was every
	// ordinary restart (#123).
	//
	// A number on disk is only as good as its claim to describe the content beside
	// it, and two things break that claim: the appliance rewriting the file and
	// keeping the key, and the daemon saving a mutation's content and dying before
	// it mints the version for it (every mutation saves first, see SaveStamp). Both
	// leave the old version against new content, and a restarted node holding that
	// is level with its peer by version and different by content -- which a
	// two-node cluster has no majority to repair, so it never converged. Content
	// therefore records the fingerprint of what the version was written against,
	// and the server resumes the clock only from a file whose content still
	// matches it; anything else starts unversioned and the startup pull adopts the
	// cluster's config, as before #123.
	Stamp Stamp `json:"config_stamp,omitzero"`
	pulselock.Mutex
}

// RemovedNode is a node that was removed, and possibly joined again under the same id.
type RemovedNode struct {
	ID string `json:"id"`
	// Change goes up by one with every removal and every join after it: odd is removed,
	// even is a member again. Of two configs the higher one knows more, whichever of them
	// has the higher version. Without it, a config that lists a node because it joined
	// again looks the same as one whose sender has not heard of the removal.
	Change int `json:"change"`
}

// RecentChanges lists the latest change to each group, floating IP and assignment, oldest first.
type RecentChanges struct {
	// Since is the config version from which on every change is listed. What is not listed is
	// as the config has it, at least as of this version.
	Since   int64          `json:"since"`
	Changes []ConfigChange `json:"changes"`
}

// ConfigChange is the last change to one thing. With an address it is that floating IP, with a
// node that group on that interface of it, and with neither the group itself.
type ConfigChange struct {
	Node      string `json:"node,omitempty"`
	Interface string `json:"interface,omitempty"`
	Address   string `json:"address,omitempty"`
	// Group is the group the address is in, empty once it is removed.
	Group string `json:"group,omitempty"`
	// Present is what the change made of it: true after a create, an add or an assign.
	Present bool `json:"present"`
	// Version is that of the config the change was published in, and Origin the node it was
	// made on. The higher one is the newer change, whichever config it is in.
	Version int64  `json:"version"`
	Origin  string `json:"origin"`
}

// Stamp is the persisted form of the server's config clock: the version, and
// the ID of the node whose mutation produced the content.
type Stamp struct {
	Version int64  `json:"version"`
	Origin  string `json:"origin"`
	// Content is the fingerprint of the shared config this version was written
	// against (the server's sharedConfigHash). Empty in a stamp written before
	// the field existed, which the server treats as not attesting to anything.
	Content string `json:"content,omitempty"`
}

// IsZero reports a stamp that carries no ordering information. Named for
// encoding/json's `omitzero`, which calls it.
func (s Stamp) IsZero() bool { return s.Version <= 0 || s.Origin == "" }

// PersistedStamp returns the stamp the config was last written at, under the
// config's own lock so a concurrent Save cannot be observed half-way.
func (c *Config) PersistedStamp() Stamp {
	c.Lock()
	defer c.Unlock()
	return c.Stamp
}

// SaveStamp records the version this content now stands at and writes the
// config, so the file carries the same clock the daemon holds in memory.
//
// A second write after the mutation's own Save rather than a stamp set before
// it, deliberately: every mutation saves its content and only then mints a
// version, and the rollback paths on a failed save rely on nothing having been
// minted. Writing twice costs a millisecond; threading the mint through twelve
// handlers' failure paths costs a version claimed for content that never landed.
//
// The price of that order is a window between the two writes in which the file
// holds the new content under the previous version. A daemon that dies in it
// leaves exactly that on disk, which is why the stamp carries a fingerprint of
// its content and the server checks it before resuming the clock.
func (c *Config) SaveStamp(stamp Stamp) error {
	c.Lock()
	defer c.Unlock()
	c.Stamp = stamp
	return c.saveLocked()
}

type Local struct {
	HealthCheckInterval int    `json:"hcs_interval"`
	FailOverInterval    int    `json:"fos_interval"`
	FailOverLimit       int    `json:"fo_limit"`
	LocalNode           string `json:"local_node"`
	ClusterToken        string `json:"cluster_token"`
	LoggingLevel        string `json:"logging_level"`
	AutoFailback        bool   `json:"auto_failback"`
	LogToFile           bool   `json:"log_to_file"`
	LogFileLocation     string `json:"log_file_location"`
	LogToSyslog         bool   `json:"log_to_syslog"`   // Enable syslog logging
	SyslogNetwork       string `json:"syslog_network"`  // Network type: "", "tcp", "udp"
	SyslogAddress       string `json:"syslog_address"`  // Syslog server address
	SyslogFacility      string `json:"syslog_facility"` // Syslog facility: LOG_LOCAL0, etc.
	SyslogTag           string `json:"syslog_tag"`      // Syslog tag
	Mode                string `json:"mode"`            // active-passive or active-active
	// NMAddressOwnership inverts how this node decides which addresses are its to
	// remove: with it set, an address on a PulseHA-managed interface that no
	// NetworkManager connection profile claims is treated as one PulseHA placed,
	// and is released when no group configures it. Off by default, and node-local
	// — it is a statement about how this box's network is managed, which a peer
	// cannot know and must not overwrite.
	NMAddressOwnership bool `json:"nm_address_ownership"`
	// TLSMode is how much the cluster requires of inter-node TLS, and it is
	// cluster-scoped: every node has to agree, because a node that requires TLS
	// cannot talk to one that does not serve it.
	//
	// Two values, and the empty string is one of them. `permissive` -- absent, or
	// anything that is not `required` -- is the phase where each node publishes
	// its certificate and the trust set accumulates while nothing depends on it,
	// and the wire stays plaintext. `required` is the flip: listeners serve
	// credentials and clients refuse a peer the config does not name.
	//
	// Defaulting to permissive rather than required is the migration (ADR-0005):
	// an existing cluster upgrades its binaries one node at a time and must keep
	// talking throughout, so a node coming up on a new build has to behave exactly
	// as the old one did until an operator says otherwise. It is also why this is
	// a string rather than a bool -- the third state this will want is
	// `permissive` meaning "serve TLS, accept plaintext", and a bool would have to
	// be replaced to say it.
	TLSMode string `json:"tls_mode,omitempty"`
}

// The two values TLSMode takes. Named here, beside the field, so the daemon's
// validation and the reader below cannot drift into disagreeing about the
// spelling of the word that decides whether a cluster is encrypted.
const (
	TLSModePermissive = "permissive"
	TLSModeRequired   = "required"
)

type Node struct {
	Hostname    string              `json:"hostname"`
	IP          string              `json:"bind_address"`
	Port        string              `json:"bind_port"`
	IPGroups    map[string][]string `json:"group_assignments"`
	Maintenance bool                `json:"maintenance,omitempty"`
	Capacity    int                 `json:"capacity,omitempty"` // Max floating IPs this node may host; 0 = unlimited
	// Witness marks the cluster's Witness: a member that never serves and is
	// never counted (docs/adr/0008-a-witness-rules-on-overlapping-claims.md).
	//
	// A distinct field rather than a kind of Maintenance, because the two are
	// opposites in the one way that matters here. Maintenance is temporary and
	// still counts toward the cluster's size; a Witness is fixed at join and
	// counts toward nothing. Read it through CountedNodeIDs and IsWitness rather
	// than ranging over Nodes, which is how a Witness gets counted by accident.
	Witness bool `json:"witness,omitempty"`
	// TLSCert is this node's public certificate, PEM encoded, as the node itself
	// published it. Never a private key.
	//
	// The first field here that is node-*owned* rather than node-local, and the
	// distinction matters to ConfigSync (ADR-0005, #111). Every other field is
	// cluster state that any node may correct: a peer can tell this node that its
	// group assignments changed. Nobody but a node can say what its certificate
	// is, so a sync adopts every other node's and never its own -- otherwise a
	// peer holding a pre-regeneration copy would hand this node back an identity
	// it no longer has.
	//
	// Empty until the node publishes, which is what the permissive phase is for:
	// the trust set accumulates while nothing depends on it.
	TLSCert string `json:"tls_cert,omitempty"`
	// WitnessAddress is where this node is reached on the Witness path, as
	// host:port on the service network -- not the heartbeat path, which is the
	// link whose failure the Witness is there to arbitrate (ADR-0008). Optional:
	// without it the Witness path falls back to bind_address and still settles a
	// crashed or frozen node, but cannot tell a broken cluster link from a dead
	// node.
	//
	// Node-owned like TLSCert: only this node can say where it listens, so a sync
	// adopts every other node's and never its own.
	WitnessAddress string `json:"witness_address,omitempty"`
}

// SyslogEnabled reports whether this node should send its log to syslog.
//
// It returns the field and nothing else, and that is the entire point of it
// existing. Two separate sites used to re-derive this from a proxy -- "the tag is
// empty, so this must be an old config, so syslog must be on" -- and both were
// wrong in the same way: an empty tag is also what a current config looks like
// when nobody set one, so `log_to_syslog: false` was ignored and an operator who
// turned syslog off still got syslog (#110).
//
// The question those sites were trying to answer is real, but it can only be
// answered where the JSON is: New() seeds this field true, Load() unmarshals the
// file over it, and so an absent key keeps the default while a present `false`
// overwrites it. After that the distinction is gone and any attempt to recover it
// downstream is a guess. Call this instead of guessing.
func (l Local) SyslogEnabled() bool {
	return l.LogToSyslog
}

// TLSRequired reports whether inter-node traffic must be TLS with peers verified
// against the cluster's trust set.
//
// The same shape as SyslogEnabled above and for the same reason: everything that
// needs the answer must read it from one place. This one carries an extra trap,
// which is that the safe default is the *falsy* one. An unset `tls_mode` is a
// cluster that has not been flipped yet, and a reader that treated "not
// permissive" as "must be required" would take every pre-flip cluster off the
// air on upgrade. So the test is for the one value that means yes, and every
// other string -- empty, `permissive`, a typo -- is no.
//
// A typo therefore fails open, which is deliberate and is not the exposure it
// looks like: the value only ever arrives through UpdateConfig, which refuses
// anything but the two names, so a typo cannot reach a config the daemon wrote.
// One hand-edited into the file leaves the cluster exactly as it was rather than
// severing it, and the alternative -- refusing to start -- turns a spelling
// mistake into an outage.
func (l Local) TLSRequired() bool {
	return l.TLSMode == TLSModeRequired
}

// New instantiates and setups up our config object
func New() (*Config, error) {
	// Create new config
	c := &Config{
		Pulse: Local{
			HealthCheckInterval: 1000,
			FailOverInterval:    5000,
			FailOverLimit:       10000,
			LoggingLevel:        "info",
			AutoFailback:        true,
			LogToFile:           false, // Default to syslog only
			LogFileLocation:     filepath.Join(CONFIG_DIR, "pulseha.log"),
			LogToSyslog:         true,
			SyslogNetwork:       "",
			SyslogAddress:       "",
			SyslogFacility:      "LOG_INFO",
			SyslogTag:           "pulseha",
			Mode:                "active-passive",
		},
		Groups:  make(map[string][]string),
		Nodes:   make(map[string]*Node),
		Plugins: make(map[string]interface{}),
	}

	// Load the config
	if err := c.Load(); err != nil {
		return nil, err
	}

	// Ensure maps are initialized
	if c.Groups == nil {
		c.Groups = make(map[string][]string)
	}
	if c.Nodes == nil {
		c.Nodes = make(map[string]*Node)
	}
	if c.Plugins == nil {
		c.Plugins = make(map[string]interface{})
	}

	// Ensure no null values in groups
	for groupName, ips := range c.Groups {
		if ips == nil {
			c.Groups[groupName] = make([]string, 0)
		}
	}

	return c, nil
}

// GetConfig - Returns a pointer to the config (not a copy to avoid copying mutex)
func (c *Config) GetConfig() *Config {
	return c
}

// NodeCount - Returns the total number of nodes in the configured cluster
func (c *Config) NodeCount() int {
	return len(c.Nodes)
}

// IsWitness reports whether n is the cluster's Witness. Nil-safe, so a lookup
// that misses reads as "not a Witness" rather than panicking.
func (n *Node) IsWitness() bool {
	return n != nil && n.Witness
}

// CountedNodeIDs returns, sorted, the IDs of the nodes that count: every
// configured node except the Witness. It is the cluster's size for quorum, its
// electorate for voting, and its membership for anything that asks "how many
// nodes is this cluster".
//
// The Witness is left out because counting it is the one way to undo what it is
// for. A two-node cluster with a Witness counted would be three, which switches
// off the two-node path that ADR-0002 depends on: a node that lost both its peer
// and the Witness would count one of three and refuse to promote, leaving the
// group dark. A two-node cluster with a Witness is a two-node cluster in every
// count.
//
// Takes the map rather than the Config because every caller already holds the
// config lock, and sync.Mutex is not reentrant.
func CountedNodeIDs(nodes map[string]*Node) []string {
	ids := make([]string, 0, len(nodes))
	for id, node := range nodes {
		if id != "" && node != nil && !node.Witness {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// CountedNodeCount is len(CountedNodeIDs(nodes)) without the allocation.
func CountedNodeCount(nodes map[string]*Node) int {
	n := 0
	for id, node := range nodes {
		if id != "" && node != nil && !node.Witness {
			n++
		}
	}
	return n
}

// GetLocalNodeUUID returns the UUID of the local node
func (c *Config) GetLocalNodeUUID() (string, error) {
	c.Lock()
	defer c.Unlock()

	// clusterCheckLocked, not ClusterCheck: the exported one takes this same lock and
	// sync.Mutex is not reentrant.
	if !c.clusterCheckLocked() {
		return "", errors.New("cluster check failed")
	}
	return c.Pulse.LocalNode, nil
}

// GetLocalNodeForBinding gets local node config for initial server binding, bypassing cluster check
func (c *Config) GetLocalNodeForBinding() (Node, error) {
	if c.Pulse.LocalNode == "" {
		return Node{}, errors.New("no local node specified")
	}
	if node, ok := c.Nodes[c.Pulse.LocalNode]; ok {
		// Create a deep copy of the node
		nodeCopy := Node{
			Hostname: node.Hostname,
			IP:       node.IP,
			Port:     node.Port,
		}
		// Deep copy the IPGroups map
		if node.IPGroups != nil {
			nodeCopy.IPGroups = make(map[string][]string)
			for k, v := range node.IPGroups {
				nodeCopy.IPGroups[k] = make([]string, len(v))
				copy(nodeCopy.IPGroups[k], v)
			}
		}
		return nodeCopy, nil
	}
	return Node{}, fmt.Errorf("local node '%s' not found in configuration", c.Pulse.LocalNode)
}

// GetLocalNode attempt to get local node definition in our config.
func (c *Config) GetLocalNode() (Node, error) {
	// One acquisition for the cluster check, the local node's id and the lookup
	// that uses it. Previously the first two each took and released the lock and
	// the map read took none, so a join writing c.Nodes could land between them:
	// the id came from before the write and the lookup ran after it.
	//
	// The deep copy below is the other half of the same requirement -- returning
	// the *Node would hand the caller a pointer into the config it is not
	// holding the lock for.
	c.Lock()
	defer c.Unlock()

	if !c.clusterCheckLocked() {
		return Node{}, errors.New("cluster check failed")
	}
	// c.Pulse.LocalNode directly rather than GetLocalNodeUUID, which takes this
	// same lock. An empty id simply misses the lookup below and reports "local
	// node not found", which is what the two-call version did.
	uuid := c.Pulse.LocalNode
	if node, ok := c.Nodes[uuid]; ok {
		// Create a deep copy of the node
		nodeCopy := Node{
			Hostname: node.Hostname,
			IP:       node.IP,
			Port:     node.Port,
		}
		// Deep copy the IPGroups map
		if node.IPGroups != nil {
			nodeCopy.IPGroups = make(map[string][]string)
			for k, v := range node.IPGroups {
				// Create a new slice for each group
				groupCopy := make([]string, len(v))
				copy(groupCopy, v)
				nodeCopy.IPGroups[k] = groupCopy
			}
		}
		return nodeCopy, nil
	}
	return Node{}, errors.New("local node not found in config")
}

func MyCaller() string {
	// we get the callers as uintptrs - but we just need 1
	fpcs := make([]uintptr, 1)
	// skip 3 levels to get to the caller of whoever called Caller()
	n := runtime.Callers(3, fpcs)
	if n == 0 {
		return "n/a" // proper error her would be better
	}
	// get the info of the actual function that's in the pointer
	fun := runtime.FuncForPC(fpcs[0] - 1)
	if fun == nil {
		return "n/a"
	}
	// return its name
	return fun.Name()
}

// Load - Used to load the config into memory
func (c *Config) Load() error {
	c.Lock()
	defer c.Unlock()

	// Initialize maps if nil
	if c.Groups == nil {
		c.Groups = make(map[string][]string)
	}
	if c.Nodes == nil {
		c.Nodes = make(map[string]*Node)
	}
	if c.Plugins == nil {
		c.Plugins = make(map[string]interface{})
	}

	// Skip loading from disk in test mode
	if os.Getenv("PULSEHA_TEST") == "true" {
		log.Debug("Test mode: skipping loading config from disk")
		return nil
	}

	// Check if config exists
	if utils.CheckFileExists(CONFIG_LOCATION) {
		b, err := ioutil.ReadFile(CONFIG_LOCATION)
		if err != nil {
			return fmt.Errorf("error reading config file: %v", err)
		}
		if err = json.Unmarshal(b, &c); err != nil {
			return fmt.Errorf("unable to unmarshal config: %v", err)
		}

		// Migrate old configs: set default syslog values if missing
		c.migrateConfig()

		if err := c.validateLocked(); err != nil {
			return fmt.Errorf("config validation failed: %v", err)
		}
	} else {
		// Create a default config
		if err := c.SaveDefaultLocalConfig(); err != nil {
			return fmt.Errorf("unable to create default config: %v", err)
		}
	}
	return nil
}

// migrateConfig ensures backward compatibility by setting default values for new fields.
//
// Called from inside Load()'s locked region, so it persists through saveLocked
// rather than Save.
func (c *Config) migrateConfig() {
	migrated := false

	// Check if syslog fields are missing and set defaults
	if c.Pulse.SyslogNetwork == "" && c.Pulse.SyslogAddress == "" &&
		c.Pulse.SyslogFacility == "" && c.Pulse.SyslogTag == "" {
		// This looks like an old config, so fill in the settings it predates.
		//
		// Deliberately not LogToSyslog. Whether an old config wanted syslog is
		// already answered, and answered correctly, by New() seeding the field
		// true before Load() unmarshals over it: a file with no `log_to_syslog`
		// key leaves the seed standing, and a file carrying `false` overwrites
		// it. That is the only point in the program where "absent" and "false"
		// are still distinguishable, and by the time this runs they are not.
		// Setting it here read every all-empty-strings config as an old one and
		// forced syslog back on over an operator's explicit false (#110).
		c.Pulse.SyslogNetwork = ""
		c.Pulse.SyslogAddress = ""
		c.Pulse.SyslogFacility = "LOG_INFO"
		c.Pulse.SyslogTag = "pulseha"
		migrated = true
		log.Debug("Migrated config: added default syslog settings")
	}

	// Save the migrated config if changes were made
	if migrated {
		if err := c.saveLocked(); err != nil {
			log.Warn("Failed to save migrated config", "error", err)
		} else {
			log.Info("Config migrated successfully with new syslog settings")
		}
	}
}

// Reload reads the config file from disk and returns it as a *new* *Config.
// The receiver is left untouched.
//
// It must not load in place. Load() json.Unmarshals straight over the receiver,
// and the receiver is the config every other goroutine is reading — none of the
// readers (ClusterCheck, GetLocalNodeUUID, Nodes[...], Groups[...]) take the
// Config's mutex, so an in-place reload rewrote the Nodes and Groups maps out
// from under them. That is a data race under -race and a "concurrent map read
// and map write" fatal error in production.
//
// Callers swap their own pointer to the returned config (see
// Server.Reconfigure). A goroutine still holding the old pointer keeps reading
// a consistent snapshot instead of watching one mutate mid-read.
func (c *Config) Reload() (*Config, error) {
	log.Info("Reloading PulseHA config", "component", "config")

	// Clone first so the disk state is applied over a copy of the current
	// in-memory state, preserving Load()'s existing semantics: keys absent
	// from the file keep their current value, and when the disk read is
	// skipped (test mode) the reload is a genuine no-op.
	fresh := c.Clone()
	if err := fresh.Load(); err != nil {
		return nil, err
	}
	return fresh, nil
}

// Clone returns a deep copy of the config that shares no mutable state with the
// receiver.
//
// A shallow copy would not be enough: json.Unmarshal reuses an existing map,
// unmarshals into the existing *Node behind a map value, and reuses a slice's
// backing array when the capacity is sufficient. Those are exactly the
// structures readers walk, so every one of them has to be fresh.
func (c *Config) Clone() *Config {
	c.Lock()
	defer c.Unlock()

	clone := &Config{
		Pulse:   c.Pulse,
		Groups:  make(map[string][]string, len(c.Groups)),
		Nodes:   make(map[string]*Node, len(c.Nodes)),
		Plugins: make(map[string]interface{}, len(c.Plugins)),
		Removed: slices.Clone(c.Removed),
		Stamp:   c.Stamp,
	}

	if c.RecentChanges != nil {
		clone.RecentChanges = &RecentChanges{
			Since:   c.RecentChanges.Since,
			Changes: slices.Clone(c.RecentChanges.Changes),
		}
	}

	for name, ips := range c.Groups {
		clone.Groups[name] = append([]string(nil), ips...)
	}

	for id, node := range c.Nodes {
		if node == nil {
			clone.Nodes[id] = nil
			continue
		}
		nodeCopy := *node
		if node.IPGroups != nil {
			nodeCopy.IPGroups = make(map[string][]string, len(node.IPGroups))
			for iface, groups := range node.IPGroups {
				nodeCopy.IPGroups[iface] = append([]string(nil), groups...)
			}
		}
		clone.Nodes[id] = &nodeCopy
	}

	// Plugin values are only ever read, and unmarshalling into an
	// interface{} map element stores a newly decoded value rather than
	// merging into the old one, so the map itself is the only thing that
	// needs to be fresh.
	for name, value := range c.Plugins {
		clone.Plugins[name] = value
	}

	return clone
}

// SaveDefaultLocalConfig - Generate a default config to write
func (c *Config) SaveDefaultLocalConfig() error {
	hostname, _ := os.Hostname()
	defaultConfig := &Config{
		Pulse: Local{
			HealthCheckInterval: 1000,
			FailOverInterval:    5000,
			FailOverLimit:       10000,
			AutoFailback:        true,
			LocalNode:           hostname,
			ClusterToken:        "",
			LoggingLevel:        "info",
			LogToFile:           false, // Default to syslog only
			LogFileLocation:     filepath.Join(CONFIG_DIR, "pulseha.log"),
			LogToSyslog:         true,
			SyslogNetwork:       "",
			SyslogAddress:       "",
			SyslogFacility:      "LOG_INFO",
			SyslogTag:           "pulseha",
			Mode:                "active-passive",
		},
		Groups:  make(map[string][]string),
		Nodes:   make(map[string]*Node),
		Plugins: make(map[string]interface{}),
	}

	// Set our config in memory
	c.Pulse = defaultConfig.Pulse
	c.Groups = defaultConfig.Groups
	c.Nodes = defaultConfig.Nodes
	c.Plugins = defaultConfig.Plugins

	// Skip writing to disk in test mode
	if os.Getenv("PULSEHA_TEST") == "true" {
		log.Debug("Test mode: skipping writing default config to disk")
		return nil
	}

	// Convert struct back to JSON format
	configJSON, err := json.MarshalIndent(c, "", "    ")
	if err != nil {
		return fmt.Errorf("failed to marshal config: %v", err)
	}

	// Create config directory if it doesn't exist
	if err := os.MkdirAll(filepath.Dir(CONFIG_LOCATION), 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %v", err)
	}

	// Save back to file
	if err := ioutil.WriteFile(CONFIG_LOCATION, configJSON, 0600); err != nil {
		return fmt.Errorf("failed to write config file: %v", err)
	}

	return nil
}

// Validate validates the config
// Validate reports whether this config is coherent.
//
// Takes the lock. Callers already holding it want validateLocked -- the lock is
// not reentrant, and Load and saveLocked both validate from inside it.
func (c *Config) Validate() error {
	c.Lock()
	defer c.Unlock()
	return c.validateLocked()
}

// validateLocked is Validate for callers already holding the lock.
//
// The split matters more than it looks. This function reads c.Pulse and calls
// clusterCheckLocked, so it has always assumed the lock was held -- while being
// named as though it took one. Load and saveLocked call it correctly from inside
// the lock; UpdateValue called it from outside, with no lock at all, which is
// the residual END-2325 handed to END-2339. Naming it for what it assumes is
// what stops the next caller getting it wrong.
func (c *Config) validateLocked() error {
	// Validate mode
	if c.Pulse.Mode != "" && c.Pulse.Mode != "active-passive" && c.Pulse.Mode != "active-active" {
		return fmt.Errorf("invalid mode %q: must be either 'active-passive' or 'active-active'", c.Pulse.Mode)
	}

	// Skip hostname validation if we're in test mode
	if os.Getenv("PULSEHA_TEST") == "true" {
		return nil
	}

	if c.Groups == nil {
		c.Groups = make(map[string][]string)
	}

	if c.Nodes == nil {
		c.Nodes = make(map[string]*Node)
	}

	if c.Plugins == nil {
		c.Plugins = make(map[string]interface{})
	}

	// Only validate cluster configuration if we're in a cluster
	if c.clusterCheckLocked() {
		// Check if we have a local node UUID set
		if c.Pulse.LocalNode == "" {
			return errors.New("local node UUID is not set")
		}

		// Verify that node exists in our config
		if _, ok := c.Nodes[c.Pulse.LocalNode]; !ok {
			return errors.New("local node UUID does not exist in nodes section")
		}
	}

	// Log interval values for debugging
	log.Debug("Validating intervals", "healthcheck", c.Pulse.HealthCheckInterval, "failover", c.Pulse.FailOverInterval, "failover_limit", c.Pulse.FailOverLimit)

	if c.Pulse.HealthCheckInterval < 1000 {
		return fmt.Errorf("health check interval must be at least 1000ms (got %d)", c.Pulse.HealthCheckInterval)
	}
	if c.Pulse.FailOverInterval < 1000 {
		return fmt.Errorf("failover interval must be at least 1000ms (got %d)", c.Pulse.FailOverInterval)
	}
	if c.Pulse.FailOverLimit < 1000 {
		return fmt.Errorf("failover limit must be at least 1000ms (got %d)", c.Pulse.FailOverLimit)
	}

	if c.Pulse.FailOverLimit < c.Pulse.FailOverInterval {
		return errors.New("failover interval must be smaller than failover limit")
	}

	return nil
}

// LocalNode - Get the local node object
func (c *Config) LocalNode() Node {
	hostname, err := utils.GetHostname()
	if err != nil {
		return Node{}
	}
	_, node, err := c.GetNodeByHostname(hostname)
	if err != nil {
		return Node{}
	}
	// Create a copy of the node to return
	return Node{
		Hostname: node.Hostname,
		IP:       node.IP,
		Port:     node.Port,
		IPGroups: node.IPGroups,
	}
}

// ClusterCheck - Check to see if wea re in a configured cluster or not.
// Synchronised because the health-check tick reaches this on every pass — through
// Member.IsLocal, which calls GetLocalNodeUUID — while a join writes c.Nodes under this same
// lock. `len` on a map is a map read, so the two raced: `-race` reported it against the
// `s.config.Nodes[nodeID] = ...` in the join handler, and it made `make testrace` fail at
// roughly a third of runs (docs/TEST-PLAN.md #87).
func (c *Config) ClusterCheck() bool {
	c.Lock()
	defer c.Unlock()
	return c.clusterCheckLocked()
}

// clusterCheckLocked is ClusterCheck for callers already holding the lock.
//
// Both exist because Validate calls this and is itself called from Load and saveLocked with
// the lock held — so a Validate that went through the exported form would deadlock the config
// load path. That asymmetry is the reason for the `Locked` suffix convention rather than a
// stylistic preference (END-2339).
func (c *Config) clusterCheckLocked() bool {
	return len(c.Nodes) > 0
}

/*
*
Returns the interface the group is assigned to
*/
func (c *Config) GetGroupIface(hostname string, groupName string) (ifaceName string, err error) {
	for _, n := range c.Nodes {
		if n.Hostname == hostname {
			for iface, groups := range n.IPGroups {
				for _, group := range groups {
					if group == groupName {
						return iface, nil
					}
				}
			}
		}
	}
	return "", errors.New("cannot find interface assignment for group")
}

/*
*
Returns the hostname for a node based of it's IP address
*/
func (c *Config) GetNodeHostnameByAddress(address string) (string, error) {
	for _, node := range c.Nodes {
		if node.IP == address {
			return node.Hostname, nil
		}
	}
	return "", errors.New("unable to find node with IP address " + address)
}

// GetNodeByHostname returns the UUID and Node for a given hostname
func (c *Config) GetNodeByHostname(hostname string) (string, *Node, error) {
	for uuid, node := range c.Nodes {
		if node.Hostname == hostname {
			return uuid, node, nil
		}
	}
	return "", nil, fmt.Errorf("unable to find node with hostname %s", hostname)
}

// GenerateNodeID generates a new UUID for a node
func (c *Config) GenerateNodeID() string {
	return uuid.New().String()
}

// UpdateValue - Update a key's value
//
// A value that fails validation, or that cannot be persisted, is rolled back. The
// setter writes straight into the live struct, so a rejected value used to stay
// there: `hcs_interval 500` returned an error to the operator and left 500 behind,
// from where every later Save() failed the same validation — including saves
// belonging to unrelated operations — and a config broadcast would have carried
// the rejected value to the rest of the cluster.
func (c *Config) UpdateValue(key string, value string) error {
	// One acquisition for the whole transaction, and it has to be: this mutates
	// c.Pulse, validates the result, persists it, and rolls the mutation back if
	// either step fails. Split across separate locked calls, another writer
	// could observe or overwrite the intermediate state, and the rollback would
	// then restore a value that was never the one it replaced.
	//
	// It ran with no lock at all until END-2339 -- the residual END-2325
	// recorded when it synchronised ClusterCheck and left this behind.
	c.Lock()
	defer c.Unlock()

	previous := c.Pulse

	if err := jsonHelper.SetStructFieldByTag(key, value, &c.Pulse); err != nil {
		return err
	}
	// The Locked forms throughout: the exported Validate and Save both take the
	// lock this already holds, and the lock is not reentrant.
	if err := c.validateLocked(); err != nil {
		c.Pulse = previous
		return fmt.Errorf("invalid configuration value: %v", err)
	}
	// Save our config with the updated info
	if err := c.saveLocked(); err != nil {
		c.Pulse = previous
		return err
	}
	return nil
}

// UpdateHostname - Changes our local node hostname and the hostname in our node section
func (c *Config) UpdateHostname(newHostname string) error {
	uuid, err := c.GetLocalNodeUUID()
	if err != nil {
		return fmt.Errorf("failed to get local node UUID: %v", err)
	}
	if node, ok := c.Nodes[uuid]; ok {
		node.Hostname = newHostname
		return nil
	}
	return errors.New("local node not found in config")
}

func (c *Config) GetPluginConfig(pName string) (interface{}, error) {
	log.Debug("Getting plugin config", "plugin", pName)
	pluginConfig := c.Plugins[pName]
	if pluginConfig != nil {
		return c.Plugins[pName], nil
	}
	return nil, errors.New("plugin does not exist in config")
}

func (c *Config) SetPluginConfig(pName string, data interface{}) error {
	log.Debug("Setting plugin config", "plugin", pName)
	_, err := c.GetPluginConfig(pName)
	if err != nil {
		c.Lock()
		c.Plugins[pName] = data
		c.Unlock()
	}
	c.Save()
	return nil
}

// Save writes the config to disk
func (c *Config) Save() error {
	c.Lock()
	defer c.Unlock()

	return c.saveLocked()
}

// saveLocked is Save with the config mutex already held by the caller.
//
// The split exists for migrateConfig, which runs inside Load()'s locked region and
// has to persist what it migrated. sync.Mutex is not reentrant, so calling the
// exported Save() from there deadlocked Load() — and with it daemon startup and
// every Reload() — for exactly the configs the migration exists to fix: one whose
// four syslog fields are all empty. Named rather than an ad-hoc unlock/relock
// because this is the sixth instance of the shape in the tree (see
// docs/TEST-PLAN.md defect #55).
func (c *Config) saveLocked() error {
	// Ensure no null values in groups
	for groupName, ips := range c.Groups {
		if ips == nil {
			c.Groups[groupName] = make([]string, 0)
		}
	}

	if err := c.validateLocked(); err != nil {
		return fmt.Errorf("validation failed: %v", err)
	}

	// Always write to disk (tests may rely on persisted config)
	data, err := json.MarshalIndent(c, "", "    ")
	if err != nil {
		return fmt.Errorf("failed to marshal config: %v", err)
	}

	if err := ioutil.WriteFile(CONFIG_LOCATION, data, 0600); err != nil {
		return fmt.Errorf("failed to write config: %v", err)
	}

	return nil
}
