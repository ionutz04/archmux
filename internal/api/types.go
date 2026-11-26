// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package api holds the wire types shared by the daemon, the CLI, the UI
// (through api/openapi.yaml) and the Ansible modules.
//
// CONTRACT: the JSON field names in this package are the public API. Change
// them only together with api/openapi.yaml, and note the change in
// docs/WORKPLAN.md ("Contract changes"). Owned by WP-core; other work
// packages propose changes, they don't edit freely.
package api

import (
	"encoding/json"
	"fmt"
	"time"
)

// VMID is the cluster-unique numeric guest ID shared by VMs and containers.
type VMID int

const (
	MinVMID VMID = 100
	MaxVMID VMID = 999999999
)

// GuestType distinguishes the two guest kinds. It is also the path segment
// in /nodes/{node}/{qemu|lxc}/{vmid}.
type GuestType string

const (
	GuestQEMU GuestType = "qemu"
	GuestLXC  GuestType = "lxc"
)

type GuestStatus string

const (
	StatusRunning GuestStatus = "running"
	StatusStopped GuestStatus = "stopped"
	StatusPaused  GuestStatus = "paused"
	StatusUnknown GuestStatus = "unknown"
)

// Lock values for VMConfig.Lock / CTConfig.Lock.
const (
	LockNone     = ""
	LockCreate   = "create"
	LockBackup   = "backup"
	LockClone    = "clone"
	LockMigrate  = "migrate"
	LockSnapshot = "snapshot"
	LockRollback = "rollback"
	LockAdopt    = "adopt"
	LockDisk     = "disk"
)

// ManagedBy values. Resources declared in archmox.yaml are "config"; the
// reconciler never deletes resources it does not manage.
const (
	ManagedByAPI    = ""
	ManagedByConfig = "config"
	ManagedByAdopt  = "adopt"
	// ManagedByTailscale marks users and ACL entries generated from
	// auth.tailscale.users. They are re-synced (and removed when their
	// mapping disappears) at start and on reload, independent of
	// resources.prune.
	ManagedByTailscale = "tailscale"
)

// ---------------------------------------------------------------- VMs

// VMConfig is the desired state of a QEMU/KVM guest. It is the source of
// truth; libvirt XML is generated from it (merged onto Libvirt.BaseXML for
// adopted guests, see docs/ARCHITECTURE.md "XML ownership").
type VMConfig struct {
	VMID        VMID     `json:"vmid"`
	Name        string   `json:"name"`
	Node        string   `json:"node"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	// OSType: l26 | win10 | win11 | other. Drives defaults (Hyper-V enlightenments, etc).
	OSType string `json:"ostype,omitempty"`
	// Machine: "q35" | "i440fx" | a pinned version such as "pc-q35-11.1".
	// On create, "q35" is resolved and pinned to the current QEMU version.
	Machine    string       `json:"machine,omitempty"`
	BIOS       string       `json:"bios,omitempty"` // seabios | ovmf
	EFIDisk    *DiskConfig  `json:"efidisk,omitempty"`
	SecureBoot bool         `json:"secureboot,omitempty"`
	TPM        *TPMConfig   `json:"tpm,omitempty"`
	CPU        CPUConfig    `json:"cpu"`
	Memory     MemoryConfig `json:"memory"`
	// Disks keyed by slot: virtio0..15, scsi0..30, sata0..5, ide0..3, unused0..N.
	Disks map[string]DiskConfig `json:"disks,omitempty"`
	// Nets keyed by slot: net0..net31.
	Nets      map[string]NICConfig `json:"nets,omitempty"`
	Display   DisplayConfig        `json:"display"`
	Serials   map[string]string    `json:"serials,omitempty"` // serial0..3: "socket" | "pty"
	Agent     AgentConfig          `json:"agent"`
	Boot      BootConfig           `json:"boot"`
	CloudInit *CloudInitConfig     `json:"cloudinit,omitempty"`
	// Protection blocks delete and disk removal.
	Protection bool           `json:"protection,omitempty"`
	Template   bool           `json:"template,omitempty"`
	Lock       string         `json:"lock,omitempty"`
	Libvirt    LibvirtBinding `json:"libvirt"`
	ManagedBy  string         `json:"managed_by,omitempty"`
	// Digest is an opaque optimistic-concurrency token (read-only; send it
	// back in updates to fail on concurrent modification).
	Digest string `json:"digest,omitempty"`
}

type CPUConfig struct {
	Sockets int     `json:"sockets"`
	Cores   int     `json:"cores"`
	Type    string  `json:"type"`            // host | host-passthrough | x86-64-v3 | named model
	Limit   float64 `json:"limit,omitempty"` // 0 = unlimited, else number of CPUs (cgroup quota)
	Units   int     `json:"units,omitempty"` // cgroup weight, default 100
	Flags   string  `json:"flags,omitempty"` // "+aes;-pcid"
}

type MemoryConfig struct {
	SizeMiB   int  `json:"size"`              // MiB
	Balloon   int  `json:"balloon,omitempty"` // min MiB; 0 = balloon device without target
	Shared    bool `json:"shared,omitempty"`  // memfd + access=shared (needed for virtiofs)
	Hugepages bool `json:"hugepages,omitempty"`
}

type TPMConfig struct {
	Version string `json:"version"` // "2.0" | "1.2"
	Volume  string `json:"volume"`  // volid of the TPM state
}

type DiskConfig struct {
	// Volume: volid "storage:volname", "none" (empty drive), "cdrom" (host drive),
	// or "path:/abs/file" for adopted images outside any archmox storage.
	Volume   string    `json:"volume"`
	Media    string    `json:"media,omitempty"`  // disk | cdrom
	SizeB    int64     `json:"size,omitempty"`   // bytes (read-only; use the resize endpoint)
	Format   string    `json:"format,omitempty"` // raw | qcow2 | vmdk
	Cache    string    `json:"cache,omitempty"`  // none | writeback | writethrough | directsync | unsafe
	Discard  bool      `json:"discard,omitempty"`
	SSD      bool      `json:"ssd,omitempty"`
	IOThread bool      `json:"iothread,omitempty"`
	AIO      string    `json:"aio,omitempty"` // native | io_uring | threads
	ReadOnly bool      `json:"readonly,omitempty"`
	Backup   *bool     `json:"backup,omitempty"` // nil = true
	Serial   string    `json:"serial,omitempty"`
	Limits   *IOLimits `json:"limits,omitempty"`
	BootIdx  int       `json:"-"`
}

type IOLimits struct {
	ReadBps   int64 `json:"mbps_rd,omitempty"`
	WriteBps  int64 `json:"mbps_wr,omitempty"`
	ReadIOPS  int64 `json:"iops_rd,omitempty"`
	WriteIOPS int64 `json:"iops_wr,omitempty"`
}

type NICConfig struct {
	Model string `json:"model"`         // virtio | e1000 | e1000e | vmxnet3 | rtl8139
	MAC   string `json:"mac,omitempty"` // generated if empty
	// Network is an archmox network ID on the guest's node: a bridge (vmbr0)
	// or a libvirt network (default, sportradar).
	Network  string  `json:"network"`
	VLAN     int     `json:"tag,omitempty"`
	Trunks   []int   `json:"trunks,omitempty"`
	MTU      int     `json:"mtu,omitempty"`
	RateMBps float64 `json:"rate,omitempty"`
	Queues   int     `json:"queues,omitempty"`
	LinkDown bool    `json:"link_down,omitempty"`
	Firewall bool    `json:"firewall,omitempty"`
}

type DisplayConfig struct {
	Type string `json:"type"` // std | virtio | qxl | serial0 | none
	// VNCListen is informational: "socket" for archmox-created guests,
	// "127.0.0.1:5900" for adopted ones. The console proxy handles both.
	VNCListen string `json:"vnc_listen,omitempty"`
}

type AgentConfig struct {
	Enabled bool `json:"enabled"`
	FSTrim  bool `json:"fstrim_cloned_disks,omitempty"`
}

type BootConfig struct {
	Order   []string     `json:"order,omitempty"` // disk/net slots: ["virtio0","net0"]
	OnBoot  bool         `json:"onboot"`
	Startup StartupOrder `json:"startup,omitempty"`
}

type StartupOrder struct {
	Order int `json:"order,omitempty"`
	Up    int `json:"up,omitempty"`   // seconds to wait after start
	Down  int `json:"down,omitempty"` // shutdown timeout seconds
}

type CloudInitConfig struct {
	User         string                 `json:"user,omitempty"`
	Password     string                 `json:"password,omitempty"` // write-only; returned as "**********"
	SSHKeys      []string               `json:"sshkeys,omitempty"`
	IPConfig     map[string]CloudInitIP `json:"ipconfig,omitempty"` // keyed by net slot: net0
	Nameserver   string                 `json:"nameserver,omitempty"`
	SearchDomain string                 `json:"searchdomain,omitempty"`
	// Snippets: volids of content type "snippets" for user/network/meta data.
	UserData    string `json:"user_data,omitempty"`
	NetworkData string `json:"network_data,omitempty"`
	MetaData    string `json:"meta_data,omitempty"`
	Upgrade     bool   `json:"upgrade,omitempty"`
}

type CloudInitIP struct {
	IP  string `json:"ip,omitempty"` // "dhcp" | "10.0.0.5/24"
	GW  string `json:"gw,omitempty"`
	IP6 string `json:"ip6,omitempty"` // "dhcp" | "auto" | "fd00::5/64"
	GW6 string `json:"gw6,omitempty"`
}

// LibvirtBinding ties a VM to its libvirt domain.
type LibvirtBinding struct {
	DomainName string `json:"domain"` // "vm-<vmid>" for new guests; original name for adopted ones
	UUID       string `json:"uuid,omitempty"`
	// Adopted guests keep their original XML as the merge base. BaseXML is
	// stored separately (store key KeyVMBaseXML) and not returned inline.
	Adopted   bool       `json:"adopted,omitempty"`
	AdoptedAt *time.Time `json:"adopted_at,omitempty"`
}

// VMStatus is the runtime view (GET .../status/current).
type VMStatus struct {
	VMID         VMID        `json:"vmid"`
	Name         string      `json:"name"`
	Status       GuestStatus `json:"status"`
	CPU          float64     `json:"cpu"` // 0..1 of allocated vCPUs
	CPUs         int         `json:"cpus"`
	Mem          int64       `json:"mem"`
	MaxMem       int64       `json:"maxmem"`
	Disk         int64       `json:"disk"`
	MaxDisk      int64       `json:"maxdisk"`
	NetIn        int64       `json:"netin"`
	NetOut       int64       `json:"netout"`
	DiskRead     int64       `json:"diskread"`
	DiskWrite    int64       `json:"diskwrite"`
	Uptime       int64       `json:"uptime"`
	PID          int         `json:"pid,omitempty"`
	Agent        bool        `json:"agent"`
	NeedsRestart bool        `json:"needs_restart"` // QEMU binary replaced on disk, or pending cold-plug changes
	Lock         string      `json:"lock,omitempty"`
	IPs          []string    `json:"ips,omitempty"` // from the guest agent
}

// PendingChange is one entry of GET .../pending: a config key whose new
// value only takes effect after a restart.
type PendingChange struct {
	Key     string          `json:"key"`
	Value   json.RawMessage `json:"value,omitempty"`
	Pending json.RawMessage `json:"pending,omitempty"`
	Delete  bool            `json:"delete,omitempty"`
}

type Snapshot struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	SnapTime    *time.Time `json:"snaptime,omitempty"`
	VMState     bool       `json:"vmstate,omitempty"`
	Parent      string     `json:"parent,omitempty"`
	Current     bool       `json:"current,omitempty"` // the pseudo-entry "current"
}

// ---------------------------------------------------------------- Containers

type CTConfig struct {
	VMID        VMID     `json:"vmid"`
	Hostname    string   `json:"hostname"`
	Node        string   `json:"node"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	OSType      string   `json:"ostype,omitempty"` // autodetected: debian|ubuntu|alpine|archlinux|fedora|...
	Arch        string   `json:"arch,omitempty"`   // amd64
	// OSTemplate is the template volume ("local:vztmpl/debian-13-default_amd64.tar.xz")
	// a container is created from. Create only (POST /nodes/{node}/lxc, or an
	// apply/Ansible entry for a CT that does not exist yet); never stored,
	// ignored for existing containers.
	OSTemplate   string                 `json:"ostemplate,omitempty"`
	Unprivileged bool                   `json:"unprivileged"`
	Features     CTFeatures             `json:"features"`
	Cores        int                    `json:"cores,omitempty"`
	CPULimit     float64                `json:"cpulimit,omitempty"`
	CPUUnits     int                    `json:"cpuunits,omitempty"`
	MemoryMiB    int                    `json:"memory"`
	SwapMiB      int                    `json:"swap"`
	RootFS       MountPoint             `json:"rootfs"`
	MountPoints  map[string]MountPoint  `json:"mountpoints,omitempty"` // mp0..mp255
	Nets         map[string]CTNICConfig `json:"nets,omitempty"`        // net0..
	Nameserver   string                 `json:"nameserver,omitempty"`
	SearchDomain string                 `json:"searchdomain,omitempty"`
	OnBoot       bool                   `json:"onboot"`
	Startup      StartupOrder           `json:"startup,omitempty"`
	Protection   bool                   `json:"protection,omitempty"`
	Template     bool                   `json:"template,omitempty"`
	Lock         string                 `json:"lock,omitempty"`
	ManagedBy    string                 `json:"managed_by,omitempty"`
	Digest       string                 `json:"digest,omitempty"`
}

type CTFeatures struct {
	Nesting bool   `json:"nesting,omitempty"`
	Keyctl  bool   `json:"keyctl,omitempty"`
	Fuse    bool   `json:"fuse,omitempty"`
	Mknod   bool   `json:"mknod,omitempty"`
	Mount   string `json:"mount,omitempty"` // "nfs;cifs"
}

type MountPoint struct {
	// Volume: volid ("local:subvol-101-disk-0"), or a host path for bind mounts ("/srv/data").
	Volume   string `json:"volume"`
	Path     string `json:"mp,omitempty"` // mount path inside the CT; "/" for rootfs
	SizeB    int64  `json:"size,omitempty"`
	ReadOnly bool   `json:"ro,omitempty"`
	Backup   *bool  `json:"backup,omitempty"`
	ACL      *bool  `json:"acl,omitempty"`
	Quota    bool   `json:"quota,omitempty"`
}

type CTNICConfig struct {
	Name     string  `json:"name"`    // eth0
	Network  string  `json:"network"` // archmox network ID (bridge or libvirt network bridge)
	MAC      string  `json:"hwaddr,omitempty"`
	IP       string  `json:"ip,omitempty"` // dhcp | manual | CIDR
	GW       string  `json:"gw,omitempty"`
	IP6      string  `json:"ip6,omitempty"` // dhcp | auto | manual | CIDR
	GW6      string  `json:"gw6,omitempty"`
	VLAN     int     `json:"tag,omitempty"`
	MTU      int     `json:"mtu,omitempty"`
	RateMBps float64 `json:"rate,omitempty"`
	Firewall bool    `json:"firewall,omitempty"`
}

type CTStatus struct {
	VMID    VMID        `json:"vmid"`
	Name    string      `json:"name"`
	Status  GuestStatus `json:"status"`
	CPU     float64     `json:"cpu"`
	CPUs    int         `json:"cpus"`
	Mem     int64       `json:"mem"`
	MaxMem  int64       `json:"maxmem"`
	Swap    int64       `json:"swap"`
	MaxSwap int64       `json:"maxswap"`
	Disk    int64       `json:"disk"`
	MaxDisk int64       `json:"maxdisk"`
	NetIn   int64       `json:"netin"`
	NetOut  int64       `json:"netout"`
	Uptime  int64       `json:"uptime"`
	PID     int         `json:"pid,omitempty"`
	Lock    string      `json:"lock,omitempty"`
	IPs     []string    `json:"ips,omitempty"`
}

// CTTemplate is an entry of the downloadable template index (aplinfo-like).
type CTTemplate struct {
	Name    string `json:"template"` // e.g. "debian-13-default_amd64.tar.xz"
	OS      string `json:"os"`
	Version string `json:"version"`
	Arch    string `json:"arch"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256,omitempty"`
	Source  string `json:"source"` // "lxc-images" | "custom"
}

// ---------------------------------------------------------------- Storage

type StorageType string

const (
	StorageDir     StorageType = "dir"
	StorageBtrfs   StorageType = "btrfs"
	StorageLVMThin StorageType = "lvmthin"
	StorageNFS     StorageType = "nfs"
	StorageZFSPool StorageType = "zfspool" // optional plugin, needs zfs-utils (AUR)
)

type ContentType string

const (
	ContentImages   ContentType = "images"
	ContentRootdir  ContentType = "rootdir"
	ContentISO      ContentType = "iso"
	ContentVZTmpl   ContentType = "vztmpl"
	ContentBackup   ContentType = "backup"
	ContentSnippets ContentType = "snippets"
	ContentImport   ContentType = "import"
)

// StorageConfig is cluster-wide (store key /storage/<id>). Nodes restricts
// where it is available; empty means all nodes.
type StorageConfig struct {
	ID       string        `json:"storage"`
	Type     StorageType   `json:"type"`
	Content  []ContentType `json:"content"`
	Nodes    []string      `json:"nodes,omitempty"`
	Shared   bool          `json:"shared,omitempty"`
	Disabled bool          `json:"disabled,omitempty"`
	// dir, btrfs: base path. nfs: local mount point (default /mnt/archmox/<id>).
	Path string `json:"path,omitempty"`
	// NoCoW: for dir storage on btrfs, set chattr +C on the images/ dir so
	// new image files are nodatacow. nil = auto (true when path is on btrfs).
	NoCoW *bool `json:"nocow,omitempty"`
	// lvmthin
	VGName   string `json:"vgname,omitempty"`
	ThinPool string `json:"thinpool,omitempty"`
	// nfs
	Server  string `json:"server,omitempty"`
	Export  string `json:"export,omitempty"`
	Options string `json:"options,omitempty"`
	// zfspool
	Pool string `json:"pool,omitempty"`
	// Default image format for new volumes on file storages.
	Format    string `json:"format,omitempty"`
	ManagedBy string `json:"managed_by,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

type StorageStatus struct {
	Storage string        `json:"storage"`
	Type    StorageType   `json:"type"`
	Content []ContentType `json:"content"`
	Active  bool          `json:"active"`
	Enabled bool          `json:"enabled"`
	Shared  bool          `json:"shared"`
	Total   int64         `json:"total"`
	Used    int64         `json:"used"`
	Avail   int64         `json:"avail"`
	Error   string        `json:"error,omitempty"`
}

// Volume is one entry of a storage's content listing.
type Volume struct {
	VolID     string      `json:"volid"`
	Content   ContentType `json:"content"`
	Format    string      `json:"format"`
	Size      int64       `json:"size"`
	Used      int64       `json:"used,omitempty"`
	VMID      VMID        `json:"vmid,omitempty"`
	Parent    string      `json:"parent,omitempty"`
	CTime     *time.Time  `json:"ctime,omitempty"`
	Notes     string      `json:"notes,omitempty"`
	Protected bool        `json:"protected,omitempty"`
}

// ---------------------------------------------------------------- Network

type NetworkType string

const (
	NetBridge   NetworkType = "bridge"
	NetBond     NetworkType = "bond"
	NetVLAN     NetworkType = "vlan"
	NetLibvirt  NetworkType = "libvirt"  // libvirt-managed (NAT/route/isolated), e.g. "default"
	NetPhysical NetworkType = "physical" // discovered NICs, read-only
)

// NetworkConfig is node-scoped (store key /network/<node>/<id>).
type NetworkConfig struct {
	ID        string      `json:"id"` // bridge/bond/vlan: the interface name; libvirt: the libvirt network name
	Node      string      `json:"node"`
	Type      NetworkType `json:"type"`
	Autostart bool        `json:"autostart"`
	Comments  string      `json:"comments,omitempty"`
	// bridge
	BridgePorts []string `json:"bridge_ports,omitempty"`
	VLANAware   bool     `json:"vlan_aware,omitempty"`
	STP         bool     `json:"stp,omitempty"`
	// bond
	Slaves         []string `json:"slaves,omitempty"`
	BondMode       string   `json:"bond_mode,omitempty"` // active-backup | 802.3ad | balance-rr | balance-xor | broadcast | balance-tlb | balance-alb
	BondHashPolicy string   `json:"bond_xmit_hash_policy,omitempty"`
	// vlan
	VLANRawDevice string `json:"vlan_raw_device,omitempty"`
	VLANID        int    `json:"vlan_id,omitempty"`
	// L3 for bridge/bond/vlan
	Method   string `json:"method,omitempty"` // static | dhcp | manual
	CIDR     string `json:"cidr,omitempty"`
	Gateway  string `json:"gateway,omitempty"`
	CIDR6    string `json:"cidr6,omitempty"`
	Gateway6 string `json:"gateway6,omitempty"`
	MTU      int    `json:"mtu,omitempty"`
	// libvirt
	Libvirt *LibvirtNetwork `json:"libvirt,omitempty"`
	// Status (read-only)
	Active    bool   `json:"active"`
	Pending   bool   `json:"pending,omitempty"` // changed but not applied yet
	ManagedBy string `json:"managed_by,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

type LibvirtNetwork struct {
	Name      string   `json:"name"`
	UUID      string   `json:"uuid,omitempty"`
	Bridge    string   `json:"bridge"`  // virbr0
	Forward   string   `json:"forward"` // nat | route | isolated | open
	CIDR      string   `json:"cidr,omitempty"`
	DHCPRange []string `json:"dhcp_range,omitempty"` // [start, end]
	Adopted   bool     `json:"adopted,omitempty"`
}

// NetworkApply is the result of POST /nodes/{node}/network/apply.
// Unless confirmed before RevertAt, the previous configuration is restored.
type NetworkApply struct {
	ApplyID  string    `json:"apply_id"`
	RevertAt time.Time `json:"revert_at"`
	UPID     UPID      `json:"upid"`
	Diff     string    `json:"diff"`
}

// ---------------------------------------------------------------- Firewall

type FirewallRule struct {
	Pos     int    `json:"pos"`
	Type    string `json:"type"`   // in | out | group
	Action  string `json:"action"` // ACCEPT | DROP | REJECT | <group name>
	Macro   string `json:"macro,omitempty"`
	Source  string `json:"source,omitempty"`
	Dest    string `json:"dest,omitempty"`
	Proto   string `json:"proto,omitempty"`
	DPort   string `json:"dport,omitempty"`
	SPort   string `json:"sport,omitempty"`
	Iface   string `json:"iface,omitempty"`
	Log     string `json:"log,omitempty"` // nolog | info | warning | ...
	Comment string `json:"comment,omitempty"`
	Enable  bool   `json:"enable"`
	// MoveTo (PUT rules/{pos} only) moves the rule to this position.
	MoveTo *int `json:"moveto,omitempty"`
}

type FirewallOptions struct {
	Enable    bool   `json:"enable"`
	PolicyIn  string `json:"policy_in,omitempty"`  // ACCEPT | DROP | REJECT
	PolicyOut string `json:"policy_out,omitempty"` // ACCEPT | DROP | REJECT
	Digest    string `json:"digest,omitempty"`
}

// FirewallGroup is a security group (cluster level). Rules of type "group"
// reference it by name in their Action.
type FirewallGroup struct {
	Group   string         `json:"group"`
	Comment string         `json:"comment,omitempty"`
	Rules   []FirewallRule `json:"rules,omitempty"` // read-only in listings; edited via .../groups/{group}
	Digest  string         `json:"digest,omitempty"`
}

// FirewallIPSet is a named set of addresses (cluster level), referenced in
// rule source/dest as "+<name>".
type FirewallIPSet struct {
	Name    string       `json:"name"`
	Comment string       `json:"comment,omitempty"`
	Entries []IPSetEntry `json:"entries,omitempty"` // read-only in listings; edited via .../ipset/{name}
	Digest  string       `json:"digest,omitempty"`
}

type IPSetEntry struct {
	CIDR    string `json:"cidr"`              // address or CIDR, IPv4 or IPv6
	NoMatch bool   `json:"nomatch,omitempty"` // exclude this range from the set
	Comment string `json:"comment,omitempty"`
}

// FirewallRuleset is the compiled nftables script of a node (read-only).
type FirewallRuleset struct {
	Enabled bool   `json:"enabled"` // archmox.yaml firewall.enabled and the cluster option
	Loaded  bool   `json:"loaded"`  // the archmox tables are currently present
	Script  string `json:"script"`
}

// ---------------------------------------------------------------- Nodes & cluster

type NodeState string

const (
	NodeOnline  NodeState = "online"
	NodeOffline NodeState = "offline"
	NodeUnknown NodeState = "unknown"
)

type Node struct {
	Name           string    `json:"node"`
	ID             string    `json:"id"` // stable node UUID, generated on first start
	Status         NodeState `json:"status"`
	Local          bool      `json:"local"`
	Version        string    `json:"version"`
	TailscaleIP    string    `json:"tailscale_ip,omitempty"`
	TailscaleDNS   string    `json:"tailscale_dns,omitempty"`
	CPU            float64   `json:"cpu"`
	MaxCPU         int       `json:"maxcpu"`
	Mem            int64     `json:"mem"`
	MaxMem         int64     `json:"maxmem"`
	Uptime         int64     `json:"uptime"`
	Kernel         string    `json:"kernel,omitempty"`
	LibvirtVersion string    `json:"libvirt_version,omitempty"`
	QEMUVersion    string    `json:"qemu_version,omitempty"`
	LXCVersion     string    `json:"lxc_version,omitempty"`
}

type ClusterRole string

const (
	RoleVoter    ClusterRole = "voter"
	RoleNonvoter ClusterRole = "nonvoter"
)

type ClusterNode struct {
	Name         string      `json:"node"`
	ID           string      `json:"id"`
	TailscaleIP  string      `json:"tailscale_ip"`
	TailscaleDNS string      `json:"tailscale_dns,omitempty"`
	Role         ClusterRole `json:"role"`
	Leader       bool        `json:"leader"`
	Online       bool        `json:"online"`
	Version      string      `json:"version"`
	Fingerprint  string      `json:"fingerprint"` // SHA-256 of the node's cluster TLS cert
	JoinedAt     time.Time   `json:"joined_at"`
}

type PendingState string

const (
	PendingDiscovered   PendingState = "pending"       // seen on the tailnet, awaiting an admin
	PendingJoining      PendingState = "joining"       // accepted, join handshake in progress
	PendingRejected     PendingState = "rejected"      // an admin rejected it; hidden unless ?all=1
	PendingIncompatible PendingState = "incompatible"  // protocol mismatch or VMID conflict
	PendingAwaitConsent PendingState = "await_consent" // candidate requires local approval of the invitation
)

// PendingNode is a tagged tailnet peer running archmoxd that is not a member.
type PendingNode struct {
	ID          string       `json:"id"` // candidate's node UUID
	Name        string       `json:"node"`
	TailscaleIP string       `json:"tailscale_ip"`
	DNSName     string       `json:"tailscale_dns"`
	Tags        []string     `json:"tags"`
	Version     string       `json:"version"`
	Fingerprint string       `json:"fingerprint"`
	Guests      int          `json:"guests"` // guests already on the candidate
	Conflicts   []VMID       `json:"conflicts,omitempty"`
	State       PendingState `json:"state"`
	Reason      string       `json:"reason,omitempty"`
	FirstSeen   time.Time    `json:"first_seen"`
	LastSeen    time.Time    `json:"last_seen"`
}

// Invitation is a join offer received by a candidate node that requires
// local consent (cluster.join.accept_invitations != "fresh"/"always").
type Invitation struct {
	ID          string    `json:"id"`
	ClusterID   string    `json:"cluster_id"`
	ClusterName string    `json:"cluster_name"`
	FromNode    string    `json:"from_node"`
	FromIP      string    `json:"from_ip"`
	Fingerprint string    `json:"fingerprint"`
	ReceivedAt  time.Time `json:"received_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type ClusterStatus struct {
	ClusterID string        `json:"cluster_id"`
	Name      string        `json:"name"`
	Mode      string        `json:"mode"` // "single" | "cluster"
	Quorate   bool          `json:"quorate"`
	Leader    string        `json:"leader"`
	Nodes     []ClusterNode `json:"nodes"`
	// Policy echoes the join/discovery settings of the config file (read-only).
	Policy *ClusterPolicy `json:"policy,omitempty"`
}

// ClusterPolicy is the read-only view of cluster.{auto_accept, join, discovery,
// max_voters} from archmox.yaml, shown on the UI's Cluster page.
type ClusterPolicy struct {
	AutoAccept        string   `json:"auto_accept"`
	AcceptInvitations string   `json:"accept_invitations"`
	DiscoveryEnabled  bool     `json:"discovery_enabled"`
	DiscoveryTags     []string `json:"discovery_tags,omitempty"`
	DiscoveryInterval string   `json:"discovery_interval,omitempty"`
	MaxVoters         int      `json:"max_voters,omitempty"`
}

// Resource is one row of GET /cluster/resources (the UI tree).
type Resource struct {
	ID       string   `json:"id"` // "node/omarchyhq", "qemu/100", "lxc/101", "storage/omarchyhq/local", "network/omarchyhq/default"
	Type     string   `json:"type"`
	Node     string   `json:"node"`
	VMID     VMID     `json:"vmid,omitempty"`
	Name     string   `json:"name,omitempty"`
	Status   string   `json:"status"`
	CPU      float64  `json:"cpu,omitempty"`
	MaxCPU   int      `json:"maxcpu,omitempty"`
	Mem      int64    `json:"mem,omitempty"`
	MaxMem   int64    `json:"maxmem,omitempty"`
	Disk     int64    `json:"disk,omitempty"`
	MaxDisk  int64    `json:"maxdisk,omitempty"`
	Uptime   int64    `json:"uptime,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Template bool     `json:"template,omitempty"`
	Storage  string   `json:"storage,omitempty"`
	Lock     string   `json:"lock,omitempty"`
	// ManagedBy: "adopt" for adopted guests/networks, "ansible" etc. for
	// objects owned by an apply owner; empty for UI/API objects.
	ManagedBy string `json:"managed_by,omitempty"`
}

// ClusterOptions are the datacenter-wide options (GET/PUT /cluster/options,
// store /cluster/options).
type ClusterOptions struct {
	Keyboard  string         `json:"keyboard,omitempty"`
	Console   string         `json:"console,omitempty"` // novnc | xtermjs
	MACPrefix string         `json:"mac_prefix,omitempty"`
	NextID    *NextIDRange   `json:"next_id,omitempty"`
	TagStyle  map[string]any `json:"tag_style,omitempty"`
	EmailFrom string         `json:"email_from,omitempty"`
	Digest    string         `json:"digest,omitempty"`
}

type NextIDRange struct {
	Lower int `json:"lower"`
	Upper int `json:"upper"`
}

// Updated is the body of PUT responses ("Updated" in the OpenAPI file).
type Updated struct {
	Changed bool   `json:"changed"`
	Digest  string `json:"digest,omitempty"`
}

// Digest formats a store revision as the API digest.
func Digest(rev uint64) string { return fmt.Sprintf("%x", rev) }

// GuestIndexEntry is the cluster-wide VMID reservation (store /cluster/vmids/<vmid>).
type GuestIndexEntry struct {
	VMID VMID      `json:"vmid"`
	Type GuestType `json:"type"`
	Node string    `json:"node"`
	Name string    `json:"name"`
	// Orphaned is set when the guest's node was removed from the cluster
	// with force (or dropped by a standalone recovery); the entry keeps the
	// VMID reserved until the guest is deleted or re-adopted.
	Orphaned bool `json:"orphaned,omitempty"`
}

// ---------------------------------------------------------------- Access

type User struct {
	UserID    string     `json:"userid"` // name@realm
	Enable    bool       `json:"enable"`
	Expire    *time.Time `json:"expire,omitempty"`
	FirstName string     `json:"firstname,omitempty"`
	LastName  string     `json:"lastname,omitempty"`
	Email     string     `json:"email,omitempty"`
	Comment   string     `json:"comment,omitempty"`
	Groups    []string   `json:"groups,omitempty"`
	// Password is write-only, used only for the "local" realm.
	Password  string `json:"password,omitempty"`
	ManagedBy string `json:"managed_by,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

type Group struct {
	GroupID   string   `json:"groupid"`
	Comment   string   `json:"comment,omitempty"`
	Members   []string `json:"members,omitempty"` // read-only, derived from users
	ManagedBy string   `json:"managed_by,omitempty"`
}

type Role struct {
	RoleID    string   `json:"roleid"`
	Privs     []string `json:"privs"`
	Builtin   bool     `json:"builtin"`
	ManagedBy string   `json:"managed_by,omitempty"`
}

// Pool groups guests and storages for delegation: an ACL entry on
// /pool/<poolid> also applies to /vms/<vmid> of every member guest and to
// /storage/<id> of every member storage (Proxmox semantics).
type Pool struct {
	PoolID    string   `json:"poolid"`
	Comment   string   `json:"comment,omitempty"`
	VMs       []VMID   `json:"vms,omitempty"`
	Storage   []string `json:"storage,omitempty"`
	ManagedBy string   `json:"managed_by,omitempty"`
	Digest    string   `json:"digest,omitempty"`
}

type ACLSubjectType string

const (
	ACLUser  ACLSubjectType = "user"
	ACLGroup ACLSubjectType = "group"
	ACLToken ACLSubjectType = "token"
)

type ACLEntry struct {
	Path      string         `json:"path"`
	Type      ACLSubjectType `json:"type"`
	UGID      string         `json:"ugid"` // userid, groupid or "userid!tokenid"
	RoleID    string         `json:"roleid"`
	Propagate bool           `json:"propagate"`
	ManagedBy string         `json:"managed_by,omitempty"`
}

type APIToken struct {
	TokenID   string     `json:"tokenid"` // short id, unique per user
	UserID    string     `json:"userid"`
	Comment   string     `json:"comment,omitempty"`
	Expire    *time.Time `json:"expire,omitempty"`
	Privsep   bool       `json:"privsep"` // true: effective privs = token ACL ∩ user ACL
	CreatedAt time.Time  `json:"created_at"`
}

// APITokenSecret is returned exactly once, on creation.
type APITokenSecret struct {
	FullTokenID string `json:"full_tokenid"` // user@realm!tokenid
	Value       string `json:"value"`
}

type Realm struct {
	Realm   string `json:"realm"`
	Type    string `json:"type"` // pam | local | tailscale
	Comment string `json:"comment,omitempty"`
	Default bool   `json:"default,omitempty"`
}

// Ticket is the PAM/local login result; the ticket is also set as the
// ArchmoxAuthCookie cookie.
type Ticket struct {
	Username  string    `json:"username"`
	Ticket    string    `json:"ticket"`
	CSRFToken string    `json:"csrf_token"`
	Expires   time.Time `json:"expires"`
}

// Me describes the calling principal (GET /access/me).
type Me struct {
	UserID      string              `json:"userid"`
	TokenID     string              `json:"tokenid,omitempty"`
	Method      string              `json:"method"` // peercred | tailscale | ticket | token | cluster
	DisplayName string              `json:"display_name,omitempty"`
	Permissions map[string][]string `json:"permissions"` // path -> privileges
}

// ---------------------------------------------------------------- Tasks

// UPID identifies a task: "UPID:<node>:<start-hex>:<seq-hex>:<type>:<id>:<userid>:".
type UPID string

type TaskState string

const (
	TaskRunning TaskState = "running"
	TaskOK      TaskState = "ok"
	TaskError   TaskState = "error"
	TaskStopped TaskState = "stopped" // aborted by a user
)

type Task struct {
	UPID       UPID       `json:"upid"`
	Node       string     `json:"node"`
	Type       string     `json:"type"` // qmstart, qmcreate, vzstart, adopt, netapply, ...
	ID         string     `json:"id"`   // object id, usually the vmid
	User       string     `json:"user"`
	StartTime  time.Time  `json:"starttime"`
	EndTime    *time.Time `json:"endtime,omitempty"`
	Status     TaskState  `json:"status"`
	ExitStatus string     `json:"exitstatus,omitempty"` // "OK" or the error message
	Progress   float64    `json:"progress,omitempty"`   // 0..1, optional
}

// TaskRef is the body of every 202 Accepted response.
type TaskRef struct {
	UPID UPID `json:"upid"`
}

type TaskLogLine struct {
	N int    `json:"n"`
	T string `json:"t"`
}

// TaskLog is the body of GET /nodes/{node}/tasks/{upid}/log.
type TaskLog struct {
	Total int           `json:"total"` // number of lines in the whole log
	Lines []TaskLogLine `json:"lines"`
}

// ---------------------------------------------------------------- Events

// Event is pushed over GET /events (SSE). Type examples: "guest.status",
// "guest.config", "task.start", "task.end", "node.status",
// "cluster.pending", "cluster.member", "storage.status", "network.pending".
type Event struct {
	Type string          `json:"type"`
	Node string          `json:"node"`
	ID   string          `json:"id"` // resource id as in Resource.ID, or the UPID
	Time time.Time       `json:"time"`
	Data json.RawMessage `json:"data,omitempty"`
}

// ---------------------------------------------------------------- Adoption

type AdoptCandidate struct {
	Kind    string       `json:"kind"` // vm | network | storage
	Name    string       `json:"name"`
	UUID    string       `json:"uuid,omitempty"`
	State   string       `json:"state"`
	Managed bool         `json:"managed"`        // already adopted
	VMID    VMID         `json:"vmid,omitempty"` // proposed or actual
	Disks   []AdoptDisk  `json:"disks,omitempty"`
	Issues  []AdoptIssue `json:"issues,omitempty"`
	// Autostart is the libvirt autostart flag (adoption keeps it unless
	// handover_autostart is set).
	Autostart bool `json:"autostart,omitempty"`
	// Nets maps the domain's interfaces to archmox networks (vm).
	Nets []AdoptNIC `json:"nets,omitempty"`
	// CreateStorages and RegisterNetworks list what the adoption creates
	// besides the guest; release removes exactly these again.
	CreateStorages   []string `json:"create_storages,omitempty"`
	RegisterNetworks []string `json:"register_networks,omitempty"`
	// Config is the archmox config the domain is imported as (dry run, vm).
	Config *VMConfig `json:"config,omitempty"`
}

type AdoptNIC struct {
	Slot    string `json:"slot"` // net0
	MAC     string `json:"mac"`
	Source  string `json:"source"`            // libvirt network or bridge name
	Network string `json:"network,omitempty"` // archmox network ID ("" = none)
}

type AdoptDisk struct {
	Target  string `json:"target"` // vda, sda
	Path    string `json:"path"`
	Slot    string `json:"slot"`  // proposed archmox slot: virtio0, sata0
	VolID   string `json:"volid"` // proposed volid, or "path:/..." if outside all storages
	Storage string `json:"storage,omitempty"`
}

type AdoptIssue struct {
	Severity string `json:"severity"` // info | warning | blocker
	Message  string `json:"message"`
}

type AdoptRequest struct {
	Kind   string `json:"kind"` // vm | network
	Name   string `json:"name"` // libvirt domain or network name
	VMID   VMID   `json:"vmid,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
	// CreateStorage: create a dir storage for disk directories not covered by any storage.
	CreateStorage bool `json:"create_storage,omitempty"`
	// HandOverAutostart: move start-on-boot from libvirt (autostart flag) to
	// archmox (boot.onboot + archmox-guests.service). Default false: libvirt
	// autostart stays as it is and onboot mirrors it (starting twice is a no-op).
	HandOverAutostart bool `json:"handover_autostart,omitempty"`
}

// ---------------------------------------------------------------- Backup (M7)

type BackupJob struct {
	ID        string        `json:"id"`
	Enabled   bool          `json:"enabled"`
	Schedule  string        `json:"schedule"` // systemd calendar spec, e.g. "daily", "Mon..Fri 02:00"
	Storage   string        `json:"storage"`
	Node      string        `json:"node,omitempty"`
	All       bool          `json:"all,omitempty"`
	VMIDs     []VMID        `json:"vmids,omitempty"`
	Exclude   []VMID        `json:"exclude,omitempty"`
	Mode      string        `json:"mode"`     // snapshot | suspend | stop
	Compress  string        `json:"compress"` // none | zstd | gzip | lzo
	Retention PruneSettings `json:"retention"`
	Notes     string        `json:"notes_template,omitempty"`
	// Protected marks the archives this job writes as protected (prune and
	// delete skip them).
	Protected bool `json:"protected,omitempty"`
	// RepeatMissed runs a job once after the daemon was down over a
	// scheduled time (systemd Persistent=true semantics).
	RepeatMissed bool   `json:"repeat_missed,omitempty"`
	ManagedBy    string `json:"managed_by,omitempty"`
	// Read-only state of this node's scheduler (never stored with the job).
	NextRun    *time.Time `json:"next_run,omitempty"`
	LastRun    *time.Time `json:"last_run,omitempty"`
	LastStatus string     `json:"last_status,omitempty"` // OK | error text
	LastUPID   UPID       `json:"last_upid,omitempty"`
}

// BackupJobState is the per-node scheduler state of a job
// (store.KeyBackupJobState).
type BackupJobState struct {
	LastRun    time.Time `json:"last_run"`
	LastStatus string    `json:"last_status,omitempty"`
	LastUPID   UPID      `json:"last_upid,omitempty"`
}

// BackupManifest is archmox-backup.json, the first member of every
// archmox backup archive (vzdump-{qemu,lxc}-<vmid>-<time>.tar[.zst|.gz]).
type BackupManifest struct {
	Version int       `json:"version"` // 1
	Type    GuestType `json:"type"`    // qemu | lxc
	VMID    VMID      `json:"vmid"`
	Node    string    `json:"node"`
	Time    time.Time `json:"time"`
	Mode    string    `json:"mode"`
	// Exactly one of VM / CT is set: the guest config at backup time.
	VM    *VMConfig    `json:"vm,omitempty"`
	CT    *CTConfig    `json:"ct,omitempty"`
	Files []BackupFile `json:"files"`
	Notes string       `json:"notes,omitempty"`
	Tool  string       `json:"tool,omitempty"` // archmox version
}

// BackupFile is one disk image (VM) or volume tarball (CT) in an archive.
type BackupFile struct {
	Slot   string `json:"slot"`   // virtio0, efidisk, rootfs, mp0
	Name   string `json:"name"`   // member name: disks/virtio0.qcow2, volumes/rootfs.tar
	Format string `json:"format"` // qcow2 | raw | tar
	Size   int64  `json:"size"`   // virtual size (disks) or volume size (CT; 0 = unlimited)
	Volume string `json:"volume"` // source volid
}

// NotificationTarget is the cluster-wide alerting target (NTF-01).
type NotificationTarget struct {
	Type       string `json:"type"` // none | sendmail | webhook | gotify
	MailTo     string `json:"mailto,omitempty"`
	WebhookURL string `json:"webhook_url,omitempty"`
	GotifyURL  string `json:"gotify_url,omitempty"`
	// GotifyToken is write-only: GET returns "**********" when one is set;
	// a PUT with that value keeps the stored token.
	GotifyToken string `json:"gotify_token,omitempty"`
	// On is the matcher: the events that are sent.
	On []string `json:"on,omitempty"` // backup-failed | backup-ok | updates | needs-restart | cluster
}

// Notification is one message sent to the target.
type Notification struct {
	Event    string    `json:"event"`    // backup-failed | backup-ok | updates | needs-restart | cluster | test
	Severity string    `json:"severity"` // info | warning | error
	Title    string    `json:"title"`
	Message  string    `json:"message"`
	Node     string    `json:"node"`
	Time     time.Time `json:"time"`
}

// PackageUpdate is one pending pacman update (GET /nodes/{node}/updates).
type PackageUpdate struct {
	Name    string `json:"name"`
	Old     string `json:"old"`
	New     string `json:"new"`
	Affects string `json:"affects,omitempty"` // "" | qemu | libvirt | kernel | lxc | archmox
}

type PruneSettings struct {
	KeepLast    int `json:"keep_last,omitempty"`
	KeepHourly  int `json:"keep_hourly,omitempty"`
	KeepDaily   int `json:"keep_daily,omitempty"`
	KeepWeekly  int `json:"keep_weekly,omitempty"`
	KeepMonthly int `json:"keep_monthly,omitempty"`
	KeepYearly  int `json:"keep_yearly,omitempty"`
}

type BackupRequest struct {
	VMIDs    []VMID `json:"vmids"`
	Storage  string `json:"storage"`
	Mode     string `json:"mode"`
	Compress string `json:"compress"`
	Notes    string `json:"notes,omitempty"`
	Protect  bool   `json:"protected,omitempty"`
}

type RestoreRequest struct {
	Archive string `json:"archive"` // volid of the backup
	VMID    VMID   `json:"vmid"`
	Storage string `json:"storage,omitempty"`
	Unique  bool   `json:"unique,omitempty"` // regenerate MACs
	Force   bool   `json:"force,omitempty"`  // overwrite an existing guest
	Start   bool   `json:"start,omitempty"`
	// StorageMap maps a source storage (of a disk or volume in the
	// archive) to a target storage; it wins over Storage for those storages.
	StorageMap map[string]string `json:"storage_map,omitempty"`
	// Name overrides the VM name / CT hostname of the restored guest.
	Name string `json:"name,omitempty"`
}

// ---------------------------------------------------------------- Declarative apply

// ApplyRequest is the body of POST /apply and the "resources" section of
// archmox.yaml. Each list is reconciled by the owning module.
type ApplyRequest struct {
	DryRun bool `json:"dry_run,omitempty"`
	// Prune deletes resources with managed_by == Owner that are not listed.
	Prune bool `json:"prune,omitempty"`
	// Owner tags created/updated resources (default "config" from the file, "ansible" from the role).
	Owner      string          `json:"owner,omitempty"`
	Storages   []StorageConfig `json:"storages,omitempty"`
	Networks   []NetworkConfig `json:"networks,omitempty"`
	Users      []User          `json:"users,omitempty"`
	Groups     []Group         `json:"groups,omitempty"`
	Roles      []Role          `json:"roles,omitempty"`
	ACL        []ACLEntry      `json:"acl,omitempty"`
	VMs        []VMConfig      `json:"vms,omitempty"`
	CTs        []CTConfig      `json:"cts,omitempty"`
	BackupJobs []BackupJob     `json:"backup_jobs,omitempty"`
	Pools      []Pool          `json:"pools,omitempty"`
}

type ApplyChange struct {
	Kind    string            `json:"kind"` // storage | network | user | group | role | acl | vm | ct | backup_job
	ID      string            `json:"id"`
	Action  string            `json:"action"`            // create | update | delete | noop
	Fields  map[string]string `json:"fields,omitempty"`  // field -> "old => new" (secrets redacted)
	Pending bool              `json:"pending,omitempty"` // takes effect after guest restart / network apply
}

type ApplyResult struct {
	Changed bool          `json:"changed"`
	Changes []ApplyChange `json:"changes"`
	UPID    UPID          `json:"upid,omitempty"` // set when applying (not dry run) needed a task
}
