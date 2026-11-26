// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package auth

// Priv is a privilege name. Modeled on Proxmox VE's privilege set; ACL
// paths are listed in docs/ARCHITECTURE.md §8.4.
type Priv string

const (
	// Guests (/vms, /vms/{vmid}) - VMs and containers share these.
	VMAllocate         Priv = "VM.Allocate"
	VMAudit            Priv = "VM.Audit"
	VMBackup           Priv = "VM.Backup"
	VMClone            Priv = "VM.Clone"
	VMConfigCDROM      Priv = "VM.Config.CDROM"
	VMConfigCPU        Priv = "VM.Config.CPU"
	VMConfigCloudinit  Priv = "VM.Config.Cloudinit"
	VMConfigDisk       Priv = "VM.Config.Disk"
	VMConfigHWType     Priv = "VM.Config.HWType"
	VMConfigMemory     Priv = "VM.Config.Memory"
	VMConfigNetwork    Priv = "VM.Config.Network"
	VMConfigOptions    Priv = "VM.Config.Options"
	VMConsole          Priv = "VM.Console"
	VMMigrate          Priv = "VM.Migrate"
	VMMonitor          Priv = "VM.Monitor"
	VMPowerMgmt        Priv = "VM.PowerMgmt"
	VMSnapshot         Priv = "VM.Snapshot"
	VMSnapshotRollback Priv = "VM.Snapshot.Rollback"
	VMGuestAgent       Priv = "VM.GuestAgent"

	// Storage (/storage, /storage/{id})
	DatastoreAllocate         Priv = "Datastore.Allocate"
	DatastoreAllocateSpace    Priv = "Datastore.AllocateSpace"
	DatastoreAllocateTemplate Priv = "Datastore.AllocateTemplate"
	DatastoreAudit            Priv = "Datastore.Audit"

	// Network (/network, /network/{node}/{id})
	NetworkUse    Priv = "Network.Use" // attach guest NICs
	NetworkAudit  Priv = "Network.Audit"
	NetworkModify Priv = "Network.Modify"

	// Nodes (/nodes, /nodes/{node})
	SysAudit     Priv = "Sys.Audit"
	SysModify    Priv = "Sys.Modify"  // network apply, services, firewall, adoption
	SysConsole   Priv = "Sys.Console" // host shell
	SysPowerMgmt Priv = "Sys.PowerMgmt"
	SysSyslog    Priv = "Sys.Syslog"

	// Cluster (/cluster)
	ClusterAudit  Priv = "Cluster.Audit"
	ClusterModify Priv = "Cluster.Modify" // accept/reject/remove nodes

	// Pools (/pool/{pool}); an ACL on a pool also covers its member guests
	// (/vms/{vmid}) and storages (/storage/{id}).
	PoolAllocate Priv = "Pool.Allocate"
	PoolAudit    Priv = "Pool.Audit"

	// Access (/access, /access/groups/{g}, /access/realm/{r})
	UserModify        Priv = "User.Modify"
	GroupAllocate     Priv = "Group.Allocate"
	PermissionsModify Priv = "Permissions.Modify"
	RealmAllocate     Priv = "Realm.Allocate"
)

// AllPrivs lists every privilege (Administrator gets all).
var AllPrivs = []Priv{
	VMAllocate, VMAudit, VMBackup, VMClone, VMConfigCDROM, VMConfigCPU, VMConfigCloudinit,
	VMConfigDisk, VMConfigHWType, VMConfigMemory, VMConfigNetwork, VMConfigOptions, VMConsole,
	VMMigrate, VMMonitor, VMPowerMgmt, VMSnapshot, VMSnapshotRollback, VMGuestAgent,
	DatastoreAllocate, DatastoreAllocateSpace, DatastoreAllocateTemplate, DatastoreAudit,
	NetworkUse, NetworkAudit, NetworkModify,
	SysAudit, SysModify, SysConsole, SysPowerMgmt, SysSyslog,
	ClusterAudit, ClusterModify,
	PoolAllocate, PoolAudit,
	UserModify, GroupAllocate, PermissionsModify, RealmAllocate,
}

// BuiltinRoles are read-only roles always present.
var BuiltinRoles = map[string][]Priv{
	"Administrator": AllPrivs,
	"NoAccess":      {},
	"Auditor":       {VMAudit, DatastoreAudit, NetworkAudit, SysAudit, ClusterAudit, PoolAudit},
	"VMAdmin": {VMAllocate, VMAudit, VMBackup, VMClone, VMConfigCDROM, VMConfigCPU, VMConfigCloudinit,
		VMConfigDisk, VMConfigHWType, VMConfigMemory, VMConfigNetwork, VMConfigOptions, VMConsole,
		VMMigrate, VMMonitor, VMPowerMgmt, VMSnapshot, VMSnapshotRollback, VMGuestAgent},
	"VMPowerUser":    {VMAudit, VMConsole, VMPowerMgmt, VMBackup, VMSnapshot, VMClone},
	"VMUser":         {VMAudit, VMConsole, VMPowerMgmt, VMConfigCDROM, VMBackup},
	"DatastoreAdmin": {DatastoreAllocate, DatastoreAllocateSpace, DatastoreAllocateTemplate, DatastoreAudit},
	"DatastoreUser":  {DatastoreAllocateSpace, DatastoreAudit},
	"NetworkAdmin":   {NetworkUse, NetworkAudit, NetworkModify},
	"NetworkUser":    {NetworkUse, NetworkAudit},
	"NodeAdmin":      {SysAudit, SysModify, SysConsole, SysPowerMgmt, SysSyslog},
	"ClusterAdmin":   {ClusterAudit, ClusterModify, SysAudit},
	"UserAdmin":      {UserModify, GroupAllocate, PermissionsModify, RealmAllocate},
	"PoolAdmin":      {PoolAllocate, PoolAudit},
	"PoolUser":       {PoolAudit},
}

// KnownPriv reports whether p is a defined privilege.
func KnownPriv(p Priv) bool {
	for _, x := range AllPrivs {
		if x == p {
			return true
		}
	}
	return false
}
