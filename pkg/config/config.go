package config

import (
	"bytes"
	"cmp"
	"encoding/json"

	"github.com/rs/zerolog"
)

type URL string

type RegistryCredentials struct {
	URL      `json:"url,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// TLSConfig holds TLS settings for secure connections.
type TLSConfig struct {
	CertFile   string `json:"cert_file,omitempty"`
	KeyFile    string `json:"key_file,omitempty"`
	CAFile     string `json:"ca_file,omitempty"`
	SkipVerify bool   `json:"skip_verify,omitempty"`
}

// SPIFFEConfig holds SPIFFE/SPIRE authentication settings.
type SPIFFEConfig struct {
	Enabled          bool   `json:"enabled,omitempty"`
	EndpointSocket   string `json:"endpoint_socket,omitempty"`
	ExpectedServerID string `json:"expected_server_id,omitempty"`
}

type MetricsConfig struct {
	CollectCPU     bool `json:"collect_cpu,omitempty"`
	CollectMemory  bool `json:"collect_memory,omitempty"`
	CollectStorage bool `json:"collect_storage,omitempty"`
}

type RegistryFallbackConfig struct {
	Enabled    bool     `json:"enabled,omitempty"`
	Registries []string `json:"registries,omitempty"`
	Runtimes   []string `json:"runtimes,omitempty"`
}

// AuditConfig controls the security-event audit log. When Enabled is false
// (default), audit events are discarded. The Syslog block selects the syslog
// destination; the Otel block additionally exports events over OTLP/HTTP.
type AuditConfig struct {
	Enabled bool        `json:"enabled,omitempty"`
	Syslog  SyslogAudit `json:"syslog,omitempty"`
	Otel    OtelAudit   `json:"otel,omitempty"`
}

// OtelAudit configures the OTLP/HTTP log export transport. Endpoint is the
// collector base URL (e.g. "http://127.0.0.1:4318"); the standard /v1/logs
// path is appended when the URL carries no path of its own.
type OtelAudit struct {
	Enabled  bool   `json:"enabled,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

// SyslogAudit configures the syslog transport. Target picks one of three sinks
// (daemon, network, file); only the fields for the chosen target are used.
type SyslogAudit struct {
	// Enabled is a pointer so an omitted field (nil) keeps the syslog transport
	// on by default (backward compatible: audit.enabled used to imply syslog).
	// Set it to false to run, for example, the otel transport on its own.
	Enabled    *bool           `json:"enabled,omitempty"`
	Target     string          `json:"target,omitempty"`      // daemon | network | file
	Tag        string          `json:"tag,omitempty"`         // RFC 5424 APP-NAME
	SocketPath string          `json:"socket_path,omitempty"` // daemon target
	Network    string          `json:"network,omitempty"`     // network target: udp | tcp
	Address    string          `json:"address,omitempty"`     // network target: host:port
	File       SyslogAuditFile `json:"file,omitempty"`        // file target
}

// SyslogAuditFile controls the rotated file used by the file target. These
// settings only apply to target=file: for the daemon target the OS rotates, and
// for the network target there is no file.
type SyslogAuditFile struct {
	Path string `json:"path,omitempty"`
	// MaxSizeMB, MaxBackups, MaxAgeDays and Compress are pointers so an omitted
	// field (nil) can be told apart from an explicit 0/false. An omitted field
	// means "use the default". An explicit 0 on MaxBackups/MaxAgeDays is a
	// deliberate "retain everything" per lumberjack semantics and is preserved.
	MaxSizeMB  *int  `json:"max_size_mb,omitempty"`
	MaxBackups *int  `json:"max_backups,omitempty"`
	MaxAgeDays *int  `json:"max_age_days,omitempty"`
	Compress   *bool `json:"compress,omitempty"`
}

// EnabledOrDefault reports whether the syslog transport should run. An omitted
// field (nil) defaults to true so existing configs keep syslog on; only an
// explicit false turns it off.
func (s SyslogAudit) EnabledOrDefault() bool {
	return s.Enabled == nil || *s.Enabled
}

// TargetOrDefault returns the configured target, or the default (file) when unset.
func (s SyslogAudit) TargetOrDefault() string {
	if s.Target == "" {
		return DefaultAuditSyslogTarget
	}

	return s.Target
}

// TagOrDefault returns the configured APP-NAME, or the default when unset.
func (s SyslogAudit) TagOrDefault() string {
	if s.Tag == "" {
		return DefaultAuditSyslogTag
	}

	return s.Tag
}

// MaxSizeMBOrDefault returns the configured rotation size, or the default when unset.
func (f SyslogAuditFile) MaxSizeMBOrDefault() int {
	if f.MaxSizeMB == nil {
		return DefaultAuditMaxSizeMB
	}

	return *f.MaxSizeMB
}

// MaxBackupsOrDefault returns the configured backup count, or the default when unset.
func (f SyslogAuditFile) MaxBackupsOrDefault() int {
	if f.MaxBackups == nil {
		return DefaultAuditMaxBackups
	}

	return *f.MaxBackups
}

// MaxAgeDaysOrDefault returns the configured retention age, or the default when unset.
func (f SyslogAuditFile) MaxAgeDaysOrDefault() int {
	if f.MaxAgeDays == nil {
		return DefaultAuditMaxAgeDays
	}

	return *f.MaxAgeDays
}

// CompressOrDefault returns the configured compression flag, or the default when unset.
func (f SyslogAuditFile) CompressOrDefault() bool {
	if f.Compress == nil {
		return DefaultAuditCompress
	}

	return *f.Compress
}

// Equal reports whether two audit configs resolve to the same effective
// settings. It compares effective values, not pointer identity, so a hot
// reload that yields fresh pointers with unchanged values is not mistaken
// for a change. The comparison is split across the nested types to keep each
// method's cyclomatic complexity low.
func (a AuditConfig) Equal(b AuditConfig) bool {
	return a.Enabled == b.Enabled && a.Syslog.equal(b.Syslog) && a.Otel == b.Otel
}

// equal compares two syslog blocks by effective value.
func (s SyslogAudit) equal(o SyslogAudit) bool {
	return s.EnabledOrDefault() == o.EnabledOrDefault() &&
		s.TargetOrDefault() == o.TargetOrDefault() &&
		s.TagOrDefault() == o.TagOrDefault() &&
		s.SocketPath == o.SocketPath &&
		s.Network == o.Network &&
		s.Address == o.Address &&
		s.File.equal(o.File)
}

// equal compares two syslog file blocks by effective value.
func (f SyslogAuditFile) equal(o SyslogAuditFile) bool {
	return f.Path == o.Path &&
		f.MaxSizeMBOrDefault() == o.MaxSizeMBOrDefault() &&
		f.MaxBackupsOrDefault() == o.MaxBackupsOrDefault() &&
		f.MaxAgeDaysOrDefault() == o.MaxAgeDaysOrDefault() &&
		f.CompressOrDefault() == o.CompressOrDefault()
}

// DirectDeliveryConfig holds settings for writing image tarballs directly
// to a Kubernetes node's image directory (e.g. k3s/RKE2 agent images dir).
// This is an experimental feature that enables satellite to deliver images
// without requiring pods to pull from a registry.
type DirectDeliveryConfig struct {
	Enabled  bool   `json:"enabled,omitempty"`
	ImageDir string `json:"image_dir,omitempty"` // auto-detected if empty
}

// PeerDescriptor is one allow-listed Satellite (or BYO registry) that may be
// copied from. Group IDs are operator- or GC-declared; they are never learned
// from the peer itself.
type PeerDescriptor struct {
	ID       string    `json:"id"`
	URL      URL       `json:"url"`
	Groups   []string  `json:"groups,omitempty"`
	Username string    `json:"username,omitempty"`
	Password string    `json:"password,omitempty"`
	TLS      TLSConfig `json:"tls,omitempty"`
}

// PeerDistributionConfig is the opt-in peer copy block. Enabled defaults to
// false, so an omitted block leaves replication unchanged.
type PeerDistributionConfig struct {
	Enabled      bool             `json:"enabled,omitempty"`
	LocalGroups  []string         `json:"local_groups,omitempty"`
	StaticPeers  []PeerDescriptor `json:"static_peers,omitempty"`
	GCPeers      []PeerDescriptor `json:"gc_peers,omitempty"`
	ReachoutSats string           `json:"reachout_sats,omitempty"` // group | global
	Timeout      string           `json:"timeout,omitempty"`       // Go duration, e.g. "30s"
	// Retries is extra attempts after the first pull. Nil means the default of 1.
	// An explicit 0 turns retries off.
	Retries     *int `json:"retries,omitempty"`
	Concurrency int  `json:"concurrency,omitempty"`
	// present is set when JSON contained the object, including {"enabled": false}.
	present bool `json:"-"`
}

// UnmarshalJSON records that the object was present. Null is treated as omitted.
func (p *PeerDistributionConfig) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		*p = PeerDistributionConfig{}
		return nil
	}

	type plain PeerDistributionConfig
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = PeerDistributionConfig(decoded)
	p.present = true
	return nil
}

// IsZero reports whether the block was omitted. An explicit JSON object is not
// omitted, even when every field is the zero value.
func (p PeerDistributionConfig) IsZero() bool {
	if p.present {
		return false
	}
	return !p.Enabled &&
		len(p.LocalGroups) == 0 &&
		len(p.StaticPeers) == 0 &&
		len(p.GCPeers) == 0 &&
		p.ReachoutSats == "" &&
		p.Timeout == "" &&
		p.Retries == nil &&
		p.Concurrency == 0
}

// PreservePeerDistribution keeps the local operator block when remote config
// omitted it. A present remote block keeps its own fields. Local static_peers
// fill that block when the remote list is empty, so a Ground Control gc_peers
// update does not drop the operator allow-list.
func PreservePeerDistribution(dst, src *PeerDistributionConfig) {
	if dst == nil || src == nil {
		return
	}
	if dst.IsZero() {
		*dst = *src
		return
	}
	if len(dst.StaticPeers) == 0 {
		dst.StaticPeers = append([]PeerDescriptor(nil), src.StaticPeers...)
	}
}

// RetainLocalSettings keeps the settings this satellite was started with when
// the fetched config leaves them unset: the bring-your-own registry and its
// credentials, direct delivery, SPIFFE and use_unsecure. Each field is filled on
// its own, and a value in the fetched config wins. These fields are omitted from
// the stored config when empty, so a fetched config cannot switch them off.
func RetainLocalSettings(remote *Config, local *AppConfig) {
	if remote == nil || local == nil {
		return
	}
	app := &remote.AppConfig
	app.BringOwnRegistry = app.BringOwnRegistry || local.BringOwnRegistry
	if app.BringOwnRegistry {
		retainRegistryCredentials(&app.LocalRegistryCredentials, local.LocalRegistryCredentials)
	}
	app.DirectDelivery.Enabled = app.DirectDelivery.Enabled || local.DirectDelivery.Enabled
	app.DirectDelivery.ImageDir = cmp.Or(app.DirectDelivery.ImageDir, local.DirectDelivery.ImageDir)
	app.SPIFFE.Enabled = app.SPIFFE.Enabled || local.SPIFFE.Enabled
	app.SPIFFE.EndpointSocket = cmp.Or(app.SPIFFE.EndpointSocket, local.SPIFFE.EndpointSocket)
	app.SPIFFE.ExpectedServerID = cmp.Or(app.SPIFFE.ExpectedServerID, local.SPIFFE.ExpectedServerID)
	app.UseUnsecure = app.UseUnsecure || local.UseUnsecure
}

// retainRegistryCredentials fills the registry fields the fetched config left
// empty. The username and password belong to the local URL, so they are not
// carried over to a different registry.
func retainRegistryCredentials(dst *RegistryCredentials, src RegistryCredentials) {
	dst.URL = cmp.Or(dst.URL, src.URL)
	if dst.URL != src.URL {
		return
	}
	dst.Username = cmp.Or(dst.Username, src.Username)
	dst.Password = cmp.Or(dst.Password, src.Password)
}

type AppConfig struct {
	GroundControlURL          URL                    `json:"ground_control_url,omitempty"`
	LogLevel                  string                 `json:"log_level,omitempty"`
	UseUnsecure               bool                   `json:"use_unsecure,omitempty"`
	StateReplicationInterval  string                 `json:"state_replication_interval,omitempty"`
	RegisterSatelliteInterval string                 `json:"register_satellite_interval,omitempty"`
	HeartbeatInterval         string                 `json:"heartbeat_interval,omitempty"`
	Metrics                   MetricsConfig          `json:"metrics,omitempty"`
	BringOwnRegistry          bool                   `json:"bring_own_registry,omitempty"`
	LocalRegistryCredentials  RegistryCredentials    `json:"local_registry,omitempty"`
	TLS                       TLSConfig              `json:"tls,omitempty"`
	SPIFFE                    SPIFFEConfig           `json:"spiffe,omitempty"`
	EncryptConfig             bool                   `json:"encrypt_config,omitempty"`
	RegistryFallback          RegistryFallbackConfig `json:"registry_fallback,omitempty"`
	HarborRegistryURL         string                 `json:"harbor_registry_url,omitempty"`
	DirectDelivery            DirectDeliveryConfig   `json:"direct_delivery,omitempty"`
	Audit                     AuditConfig            `json:"audit,omitempty"`
	PeerDistribution          PeerDistributionConfig `json:"peer_distribution,omitzero"`
}

type StateConfig struct {
	RegistryCredentials RegistryCredentials `json:"auth,omitempty"`
	StateURL            string              `json:"state,omitempty"`
}

type Config struct {
	StateConfig StateConfig `json:"state_config,omitempty"`
	AppConfig   AppConfig   `json:"app_config,omitempty"`
}

var validLogLevels = map[string]bool{
	zerolog.LevelDebugValue: true,
	zerolog.LevelInfoValue:  true,
	zerolog.LevelWarnValue:  true,
	zerolog.LevelErrorValue: true,
	zerolog.LevelFatalValue: true,
	zerolog.LevelPanicValue: true,
}
