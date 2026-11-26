// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Short aliases for the generated OpenAPI schema types.
import type { components } from "./schema";

type S = components["schemas"];

export type VersionInfo = S["VersionInfo"];
export type Me = S["Me"];
export type Ticket = S["Ticket"];
export type Realm = S["Realm"];
export type User = S["User"];
export type Group = S["Group"];
export type Role = S["Role"];
export type ACLEntry = S["ACLEntry"];
export type APIToken = S["APIToken"];
export type APITokenSecret = S["APITokenSecret"];

export type Task = S["Task"];
export type TaskRef = S["TaskRef"];
export type TaskLog = S["TaskLog"];
export type ApiEvent = S["Event"];
export type Check = S["Check"];
export type Resource = S["Resource"];
export type ClusterOptions = S["ClusterOptions"];
export type ClusterStatus = S["ClusterStatus"];
export type ClusterPolicy = S["ClusterPolicy"];
export type ClusterNode = S["ClusterNode"];
export type PendingNode = S["PendingNode"];
export type Invitation = S["Invitation"];
export type ApplyRequest = S["ApplyRequest"];
export type ApplyResult = S["ApplyResult"];

export type Node = S["Node"];
export type Service = S["Service"];
export type PackageUpdate = S["PackageUpdate"];
export type DNSConfig = S["DNSConfig"];

export type VMConfig = S["VMConfig"];
export type VMStatus = S["VMStatus"];
export type DiskConfig = S["DiskConfig"];
export type NICConfig = S["NICConfig"];
export type CloudInitConfig = S["CloudInitConfig"];
export type PendingChange = S["PendingChange"];
export type Snapshot = S["Snapshot"];
export type ConfigUpdate = S["ConfigUpdate"];
export type CloneRequest = S["CloneRequest"];

export type CTConfig = S["CTConfig"];
export type CTStatus = S["CTStatus"];
export type CTNICConfig = S["CTNICConfig"];
export type MountPoint = S["MountPoint"];
export type CTTemplate = S["CTTemplate"];

export type ContentType = S["ContentType"];
export type StorageConfig = S["StorageConfig"];
export type StorageStatus = S["StorageStatus"];
export type Volume = S["Volume"];
export type Disk = S["Disk"];

export type NetworkType = S["NetworkType"];
export type NetworkConfig = S["NetworkConfig"];
export type NetworkApply = S["NetworkApply"];

export type FirewallRule = S["FirewallRule"];
export type FirewallOptions = S["FirewallOptions"];
export type FirewallGroup = S["FirewallGroup"];
export type FirewallIPSet = S["FirewallIPSet"];
export type IPSetEntry = S["IPSetEntry"];
export type FirewallRuleset = S["FirewallRuleset"];
export type Pool = S["Pool"];

export type AdoptCandidate = S["AdoptCandidate"];
export type AdoptRequest = S["AdoptRequest"];

export type BackupJob = S["BackupJob"];
export type BackupRequest = S["BackupRequest"];
export type RestoreRequest = S["RestoreRequest"];
export type PruneSettings = S["PruneSettings"];
export type NotificationTarget = S["NotificationTarget"];

export type GuestType = "qemu" | "lxc";
export type RRDPoint = { time?: number; [k: string]: number | undefined };
export type Timeframe = "hour" | "day" | "week" | "month" | "year";
