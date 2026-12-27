package store

import "time"

// Settings is the global, UI-editable configuration of the host.
type Settings struct {
	PublicURL string           `json:"public_url"` // base URL used to build webhook URLs shown in the UI
	Network   NetworkSettings  `json:"network"`
	Build     BuildSettings    `json:"build"`
	Proxy     ProxySettings    `json:"proxy"`
	Storage   StorageSettings  `json:"storage"`
	Notify    NotifySettings   `json:"notify"`
	Security  SecuritySettings `json:"security"`
	APIToken  string           `json:"api_token"` // optional bearer token for automation (API and CLI)
}

// SecuritySettings isolate what runs on the host from FireStarter and from
// each other.
type SecuritySettings struct {
	// TrustedProxies are the addresses (CIDRs) whose X-Forwarded-For and
	// X-Forwarded-Proto headers are believed: a reverse proxy in front of the
	// dashboard. Requests from anywhere else are judged by the connection.
	TrustedProxies []string `json:"trusted_proxies"`
	// Jailer runs every Firecracker process through Firecracker's jailer: a
	// chroot with only the VM's files, an unprivileged user per VM, its own
	// cgroup and (when Cgroups is on) CPU, memory and process limits.
	Jailer      bool   `json:"jailer"`
	JailerBin   string `json:"jailer_bin"`
	JailUIDBase int    `json:"jail_uid_base"` // VMs run as uid/gid JailUIDBase+n
	JailCgroups bool   `json:"jail_cgroups"`
	// BuildUser runs kraft builds (which execute the repository's Makefiles
	// and build scripts on the host) as this unprivileged user. "" = as root.
	BuildUser string `json:"build_user"`
	// BuildkitHost is the BuildKit daemon kraft uses for Dockerfile root
	// filesystems when builds run as BuildUser (which has no Docker access).
	BuildkitHost string `json:"buildkit_host"`
}

// NotifySettings configures where events (deploys, crashes, health, disk) are sent.
type NotifySettings struct {
	Telegram TelegramNotify `json:"telegram"`
	Webhook  WebhookNotify  `json:"webhook"`
	Events   NotifyEvents   `json:"events"`
}

type TelegramNotify struct {
	Enabled  bool   `json:"enabled"`
	BotToken string `json:"bot_token"` // from @BotFather
	ChatID   string `json:"chat_id"`   // user, group or channel id (or @channelname)
}

// WebhookNotify POSTs a JSON event to URL. With a secret, the body is signed:
// X-FireStarter-Signature: sha256=<hex HMAC-SHA256 of the body>.
type WebhookNotify struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
	Secret  string `json:"secret"`
}

// AppNotify sends an app's events somewhere else than the system
// configuration (e.g. the team that owns it). Without Custom the system
// configuration applies.
type AppNotify struct {
	Custom bool `json:"custom"`
	NotifySettings
}

type NotifyEvents struct {
	DeploySucceeded bool `json:"deploy_succeeded"`
	DeployFailed    bool `json:"deploy_failed"`
	Crashed         bool `json:"crashed"`   // VM exited unexpectedly / crash loop
	Unhealthy       bool `json:"unhealthy"` // health check started failing / recovered
	DiskLow         bool `json:"disk_low"`
}

type NetworkSettings struct {
	Bridge      string   `json:"bridge"`       // e.g. fsbr0
	Subnet      string   `json:"subnet"`       // CIDR, e.g. 10.88.0.0/24; the gateway is the first host address
	NAT         bool     `json:"nat"`          // masquerade VM traffic leaving the host
	EgressIface string   `json:"egress_iface"` // restrict NAT to this interface; empty = any non-bridge interface
	DNS         []string `json:"dns"`          // nameservers handed to guests
	IsolateVMs  bool     `json:"isolate_vms"`  // bridge port isolation: VMs cannot talk to each other
	DockerFix   bool     `json:"docker_fix"`   // add DOCKER-USER accept rules so Docker's FORWARD DROP does not block VMs
	// VMs only reach the host itself (as opposed to the internet through it)
	// on these TCP ports, plus the built-in proxy's ports and DNS when the
	// gateway is a nameserver. HostAccess lifts the filter entirely.
	HostPorts  []int `json:"host_ports"`
	HostAccess bool  `json:"host_access"`
}

type BuildSettings struct {
	KraftBin        string `json:"kraft_bin"`
	FirecrackerBin  string `json:"firecracker_bin"`
	DockerBin       string `json:"docker_bin"`
	MicroVMKernel   string `json:"microvm_kernel"` // default vmlinux for Dockerfile-based microVMs
	Arch            string `json:"arch"`           // x86_64 / arm64
	MaxConcurrent   int    `json:"max_concurrent"`
	BuildTimeoutMin int    `json:"build_timeout_min"`
}

// StorageSettings controls retention, cache limits and volume limits.
// For cache caps, the free-space guard and the volume quota, 0 means "no limit".
type StorageSettings struct {
	KeepDeployments    int `json:"keep_deployments"`     // older deployments whose artifacts are kept for rollback
	HistoryKeep        int `json:"history_keep"`         // deployment records (and build logs) kept per app
	ConsoleLogMaxMB    int `json:"console_log_max_mb"`   // console.log is rotated to console.log.1 past this size
	DockerCacheMaxGB   int `json:"docker_cache_max_gb"`  // docker build cache cap
	KraftCacheMaxGB    int `json:"kraft_cache_max_gb"`   // FireStarter's KraftKit package cache cap
	MinFreeGB          int `json:"min_free_gb"`          // builds refuse to start below this much free space
	CleanupIntervalMin int `json:"cleanup_interval_min"` // how often the janitor runs
	MaxVolumeGB        int `json:"max_volume_gb"`        // largest single volume
	MaxVolumesPerApp   int `json:"max_volumes_per_app"`
	VolumeQuotaGB      int `json:"volume_quota_gb"` // total provisioned size of all volumes on the host
}

type ProxySettings struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"` // builtin (FireStarter listens on 80/443) / traefik (Traefik reads routes from FireStarter)
	// builtin mode
	HTTPAddr  string `json:"http_addr"`
	HTTPSAddr string `json:"https_addr"`
	ACME      bool   `json:"acme"` // automatic Let's Encrypt certificates for app domains
	ACMEEmail string `json:"acme_email"`
	// DashboardDomain serves the dashboard on its own domain: through the
	// built-in proxy (with a Let's Encrypt certificate when ACME is on) or
	// through Traefik (routed to Traefik.DashboardURL).
	DashboardDomain string `json:"dashboard_domain"`
	// traefik mode
	Traefik TraefikSettings `json:"traefik"`
}

const (
	ProxyBuiltin = "builtin"
	ProxyTraefik = "traefik"
)

// TraefikSettings describes how FireStarter's routes are presented to a
// Traefik instance that polls them through its HTTP provider.
type TraefikSettings struct {
	Token           string `json:"token"`             // the provider endpoint requires it (bearer header or ?token=)
	HTTPEntryPoint  string `json:"http_entry_point"`  // Traefik entry point for plain HTTP, e.g. web
	HTTPSEntryPoint string `json:"https_entry_point"` // Traefik entry point for HTTPS, e.g. websecure
	TLS             bool   `json:"tls"`               // serve apps on the HTTPS entry point
	CertResolver    string `json:"cert_resolver"`     // certificate resolver defined in Traefik's static config
	RedirectHTTPS   bool   `json:"redirect_https"`    // redirect the HTTP entry point to HTTPS
	WakeListen      string `json:"wake_listen"`       // FireStarter's wake endpoint for scale-to-zero apps
	WakeURL         string `json:"wake_url"`          // how Traefik reaches it; empty = http://<wake_listen>
	DashboardURL    string `json:"dashboard_url"`     // how Traefik reaches the dashboard; empty = http://127.0.0.1:<dashboard port>
}

// Builtin reports whether FireStarter's own listeners serve the domains.
func (p ProxySettings) Builtin() bool { return p.Mode != ProxyTraefik }

func DefaultSettings() Settings {
	return Settings{
		PublicURL: "http://localhost:8080",
		Network: NetworkSettings{
			Bridge: "fsbr0", Subnet: "10.88.0.0/24", NAT: true,
			DNS: []string{"1.1.1.1", "8.8.8.8"}, DockerFix: true,
		},
		Build: BuildSettings{
			KraftBin: "kraft", FirecrackerBin: "firecracker", DockerBin: "docker",
			Arch: "x86_64", MaxConcurrent: 2, BuildTimeoutMin: 30,
		},
		Storage: StorageSettings{
			KeepDeployments: 3, HistoryKeep: 30, ConsoleLogMaxMB: 20, DockerCacheMaxGB: 10,
			KraftCacheMaxGB: 5, MinFreeGB: 2, CleanupIntervalMin: 60, MaxVolumeGB: 100, MaxVolumesPerApp: 8,
		},
		Security: SecuritySettings{
			TrustedProxies: []string{"127.0.0.0/8", "::1/128"},
			Jailer:         true, JailerBin: "jailer", JailUIDBase: 900000, JailCgroups: true,
			BuildUser: "firestarter-build", BuildkitHost: "unix:///run/firestarter-buildkit/buildkitd.sock",
		},
		Notify: NotifySettings{Events: NotifyEvents{DeploySucceeded: true, DeployFailed: true, Crashed: true, Unhealthy: true, DiskLow: true}},
		Proxy: ProxySettings{Mode: ProxyBuiltin, HTTPAddr: ":80", HTTPSAddr: ":443", Traefik: TraefikSettings{
			HTTPEntryPoint: "web", HTTPSEntryPoint: "websecure", TLS: true, CertResolver: "letsencrypt",
			RedirectHTTPS: true, WakeListen: "127.0.0.1:8099",
		}},
	}
}

// SourceKind describes how FireStarter authenticates against a git forge.
type SourceKind string

const (
	SourceGitHubApp SourceKind = "github_app" // GitHub App: installation tokens + app-wide webhook
	SourceForgejo   SourceKind = "forgejo"    // Forgejo/Gitea: optional API token for HTTPS clones
	SourceGitHub    SourceKind = "github"     // plain GitHub (deploy keys / public repos)
)

type Source struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Kind          SourceKind `json:"kind"`
	BaseURL       string     `json:"base_url"`       // web URL, e.g. https://github.com or https://codeberg.org
	APIURL        string     `json:"api_url"`        // e.g. https://api.github.com
	AppID         string     `json:"app_id"`         // GitHub App
	AppSlug       string     `json:"app_slug"`       // GitHub App
	PrivateKey    string     `json:"private_key"`    // GitHub App PEM (never returned by the API)
	WebhookSecret string     `json:"webhook_secret"` // GitHub App webhook secret
	Token         string     `json:"token"`          // Forgejo access token (never returned by the API)
	CreatedAt     time.Time  `json:"created_at"`
}

type AppKind string

const (
	KindUnikernel AppKind = "unikernel" // built with kraft
	KindMicroVM   AppKind = "microvm"   // Dockerfile -> ext4 rootfs + Linux kernel
)

type PortMap struct {
	HostPort  int    `json:"host_port"`
	GuestPort int    `json:"guest_port"`
	Proto     string `json:"proto"` // tcp / udp
}

type BuildConfig struct {
	ContextDir     string            `json:"context_dir"` // subdirectory of the repo
	Kraftfile      string            `json:"kraftfile"`   // unikernel: alternative Kraftfile path
	Target         string            `json:"target"`      // unikernel: kraft target name
	RootfsType     string            `json:"rootfs_type"` // unikernel: cpio / erofs
	Dockerfile     string            `json:"dockerfile"`  // microvm
	BuildArgs      map[string]string `json:"build_args"`
	NoCache        bool              `json:"no_cache"`
	KernelOverride string            `json:"kernel_override"` // path to a kernel on the host
	RootfsSizeMB   int               `json:"rootfs_size_mb"`  // microvm: 0 = auto
	ExtraFlags     []string          `json:"extra_flags"`     // passed verbatim to kraft build / docker build
}

type RuntimeConfig struct {
	VCPUs    int               `json:"vcpus"`
	MemoryMB int               `json:"memory_mb"`
	Env      map[string]string `json:"env"`
	// Secrets are environment variables stored encrypted (see Store.Seal); the
	// API never returns their values. MicroVMs receive env and secrets on a
	// read-only drive, unikernels on the kernel command line.
	Secrets map[string]string `json:"secrets,omitempty"`
	// ZeroDowntime boots a new deployment next to the running one and switches
	// traffic once it answers (apps without volumes that have a guest port).
	ZeroDowntime bool   `json:"zero_downtime,omitempty"`
	Args         string `json:"args"`        // application arguments
	KernelArgs   string `json:"kernel_args"` // extra kernel command line
	BootArgs     string `json:"boot_args"`   // full override of the kernel command line
	Restart      string `json:"restart"`     // always / on-failure / never
	// StopTimeoutSec is how long a stop waits for the app to exit by itself
	// (it gets SIGTERM) before the VM is killed. 0 = DefaultStopTimeoutSec.
	StopTimeoutSec int    `json:"stop_timeout_sec,omitempty"`
	HealthPath     string `json:"health_path"` // HTTP path probed on ProxyPort
	SMT            bool   `json:"smt"`
	TrackDirty     bool   `json:"track_dirty"`
	// Balloon adds a virtio-balloon with free page reporting (microVMs only):
	// the guest kernel hands memory it frees back to the host, so the VM's
	// host RSS and its suspend snapshot follow what the guest uses rather
	// than its peak. Needs CONFIG_VIRTIO_BALLOON and CONFIG_PAGE_REPORTING.
	Balloon bool        `json:"balloon"`
	Scale   ScaleConfig `json:"scale"`
}

// ScaleConfig controls scale-to-zero: an idle VM is suspended to a snapshot
// (or shut down) and resumed (or booted) again by the next request that reaches it through the reverse proxy or a TCP port
// forward.
type ScaleConfig struct {
	ToZero         bool   `json:"to_zero"`
	Mode           string `json:"mode"`             // suspend (snapshot to disk, the default) / stop (cold boot on wake)
	IdleMin        int    `json:"idle_min"`         // minutes without traffic before the VM sleeps
	WakeTimeoutSec int    `json:"wake_timeout_sec"` // how long a request waits for the guest port to accept
}

// Suspend reports whether sleeping keeps the VM's memory in a snapshot.
func (c ScaleConfig) Suspend() bool { return c.Mode != "stop" }

const (
	DefaultIdleMin        = 10
	DefaultWakeTimeoutSec = 30
)

func (c ScaleConfig) Idle() time.Duration {
	if c.IdleMin <= 0 {
		return DefaultIdleMin * time.Minute
	}
	return time.Duration(c.IdleMin) * time.Minute
}

const DefaultStopTimeoutSec = 30

// StopTimeout is how long a stop waits for the guest to shut down cleanly.
func (r RuntimeConfig) StopTimeout() time.Duration {
	if r.StopTimeoutSec <= 0 {
		return DefaultStopTimeoutSec * time.Second
	}
	return time.Duration(r.StopTimeoutSec) * time.Second
}

func (c ScaleConfig) WakeTimeout() time.Duration {
	if c.WakeTimeoutSec <= 0 {
		return DefaultWakeTimeoutSec * time.Second
	}
	return time.Duration(c.WakeTimeoutSec) * time.Second
}

type NetConfig struct {
	IP        string    `json:"ip"` // static guest IP, assigned on create
	MAC       string    `json:"mac"`
	Ports     []PortMap `json:"ports"`      // host port forwards (DNAT)
	Domains   []string  `json:"domains"`    // reverse proxy host names
	ProxyPort int       `json:"proxy_port"` // guest port the reverse proxy targets
	NoEgress  bool      `json:"no_egress"`  // block traffic from this VM leaving the host
	// AltIP is the second address of zero-downtime apps: a new deployment boots
	// on it, and IP and AltIP swap once traffic has moved over.
	AltIP string `json:"alt_ip,omitempty"`
	Slot  int    `json:"slot,omitempty"` // 0/1: which tap/run dir the live VM uses
	// PrivateNetwork names a private network: its members reach each other,
	// other VMs cannot reach them (the host, proxy and port forwards still can).
	PrivateNetwork string `json:"private_network,omitempty"`
	RateMbps       int    `json:"rate_mbps"` // firecracker tx/rx rate limit, 0 = unlimited
	// Traefik middlewares applied to the app's routers in traefik proxy mode,
	// e.g. "auth@file" (defined in Traefik's own configuration).
	Middlewares []string `json:"middlewares"`
}

// Volume is a persistent ext4 disk attached to an app's VM. It lives outside
// deployments, so its contents survive redeploys and rollbacks.
type Volume struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	SizeMB      int       `json:"size_mb"`    // desired size; growing is applied on the next boot
	MountPath   string    `json:"mount_path"` // microVM: mounted by /firestarter-init
	ReadOnly    bool      `json:"read_only"`
	Preallocate bool      `json:"preallocate"` // reserve all blocks on the host instead of a sparse file
	CreatedAt   time.Time `json:"created_at"`
}

type App struct {
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	Group      string        `json:"group,omitempty"` // free-form label the dashboard groups apps by
	Notify     AppNotify     `json:"notify"`          // per-app notification override
	Kind       AppKind       `json:"kind"`
	SourceID   string        `json:"source_id"` // empty = public repo or deploy key
	RepoURL    string        `json:"repo_url"`
	Image      string        `json:"image,omitempty"` // microVM from a container image instead of a repository
	Branch     string        `json:"branch"`
	AutoDeploy bool          `json:"auto_deploy"`
	Build      BuildConfig   `json:"build"`
	Runtime    RuntimeConfig `json:"runtime"`
	Net        NetConfig     `json:"net"`
	Volumes    []Volume      `json:"volumes"`

	WebhookSecret string `json:"webhook_secret"`
	DeployKeyPub  string `json:"deploy_key_pub"`
	DeployKeyPriv string `json:"deploy_key_priv"` // never returned by the API
	UseDeployKey  bool   `json:"use_deploy_key"`

	// Runtime state.
	Desired          string    `json:"desired"`  // running / stopped
	Sleeping         bool      `json:"sleeping"` // scaled to zero; woken by the next request
	ActiveDeployment string    `json:"active_deployment"`
	PID              int       `json:"pid"`
	CreatedAt        time.Time `json:"created_at"`
}

type DeployStatus string

const (
	DepQueued    DeployStatus = "queued"
	DepBuilding  DeployStatus = "building"
	DepStarting  DeployStatus = "starting"
	DepRunning   DeployStatus = "running"
	DepFailed    DeployStatus = "failed"
	DepCancelled DeployStatus = "cancelled"
	DepReplaced  DeployStatus = "replaced"
)

type Deployment struct {
	ID         string       `json:"id"`
	AppID      string       `json:"app_id"`
	Commit     string       `json:"commit"`
	Message    string       `json:"message"`
	Trigger    string       `json:"trigger"` // manual / webhook:github / webhook:forgejo / restart
	Status     DeployStatus `json:"status"`
	Error      string       `json:"error"`
	Kernel     string       `json:"kernel"`
	Initrd     string       `json:"initrd"`
	Rootfs     string       `json:"rootfs"`
	EntryArgs  string       `json:"entry_args"`          // args baked from the image (microvm)
	EnvDrive   bool         `json:"env_drive,omitempty"` // microVM init reads env from a drive, not the kernel command line
	Agent      bool         `json:"agent,omitempty"`     // rootfs contains the guest agent (shell over vsock)
	Pruned     bool         `json:"pruned"`              // artifacts were deleted by retention
	CreatedAt  time.Time    `json:"created_at"`
	FinishedAt *time.Time   `json:"finished_at"`
}
