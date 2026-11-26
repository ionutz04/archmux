// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { lazy } from "react";
import {
  IconAffiliate,
  IconBuildingFactory2,
  IconCloudUpload,
  IconDatabase,
  IconFileCode,
  IconFlame,
  IconKey,
  IconListDetails,
  IconPackages,
  IconStack2,
  IconList,
  IconLock,
  IconSettings,
  IconShieldLock,
  IconUser,
  IconUsersGroup,
  IconWorld,
} from "@tabler/icons-react";
import { Badge } from "@mantine/core";
import { $api } from "../../api/client";
import { ObjectView } from "../../components/ObjectView";
import { DatacenterSummary } from "./DatacenterSummary";

const ClusterPage = lazy(() => import("./ClusterPage"));
const OptionsPage = lazy(() => import("./OptionsPage"));
const StorageList = lazy(() => import("../storage/StorageList"));
const BackupJobs = lazy(() => import("./BackupJobs"));
const ApplyPage = lazy(() => import("./ApplyPage"));
const DatacenterTasks = lazy(() => import("./DatacenterTasks"));
const Users = lazy(() => import("../access/Users"));
const Groups = lazy(() => import("../access/Groups"));
const Roles = lazy(() => import("../access/Roles"));
const ACL = lazy(() => import("../access/ACL"));
const Tokens = lazy(() => import("../access/Tokens"));
const Realms = lazy(() => import("../access/Realms"));
const FirewallPanel = lazy(() => import("../firewall/FirewallPanel"));
const SecurityGroups = lazy(() => import("../firewall/SecurityGroups"));
const IPSets = lazy(() => import("../firewall/IPSets"));
const Pools = lazy(() => import("../access/Pools"));

const ic = { size: 16 };

export default function DatacenterView() {
  const status = $api.useQuery("get", "/cluster/status");
  const pending = $api.useQuery("get", "/cluster/pending", {}, { refetchInterval: 30_000, retry: false });
  const nPending = (pending.data ?? []).filter((p) => p.state === "pending" || p.state === "await_consent").length;
  return (
    <ObjectView
      base="/datacenter"
      icon={<IconBuildingFactory2 />}
      title={status.data?.mode === "cluster" ? `Datacenter (${status.data.name})` : "Datacenter"}
      badges={
        <>
          <Badge variant="light" color={status.data?.mode === "cluster" ? "blue" : "gray"}>
            {status.data?.mode === "cluster" ? `${status.data.nodes?.length ?? 0} nodes` : "single node"}
          </Badge>
          {nPending > 0 && (
            <Badge color="orange" variant="filled">
              {nPending} pending node{nPending > 1 ? "s" : ""}
            </Badge>
          )}
        </>
      }
      tabs={[
        { value: "summary", label: "Summary", icon: <IconList {...ic} />, render: () => <DatacenterSummary /> },
        { value: "cluster", label: "Cluster", icon: <IconAffiliate {...ic} />, render: () => <ClusterPage /> },
        { value: "options", label: "Options", icon: <IconSettings {...ic} />, render: () => <OptionsPage /> },
        { value: "storage", label: "Storage", icon: <IconDatabase {...ic} />, render: () => <StorageList /> },
        { value: "backup", label: "Backup", icon: <IconCloudUpload {...ic} />, render: () => <BackupJobs /> },
        { value: "apply", label: "Declarative apply", icon: <IconFileCode {...ic} />, render: () => <ApplyPage /> },
        { value: "tasks", label: "Tasks", icon: <IconList {...ic} />, render: () => <DatacenterTasks /> },
        { value: "users", label: "Users", icon: <IconUser {...ic} />, render: () => <Users />, section: "Permissions" },
        { value: "groups", label: "Groups", icon: <IconUsersGroup {...ic} />, render: () => <Groups /> },
        { value: "roles", label: "Roles", icon: <IconShieldLock {...ic} />, render: () => <Roles /> },
        { value: "acl", label: "ACL", icon: <IconLock {...ic} />, render: () => <ACL /> },
        { value: "tokens", label: "API tokens", icon: <IconKey {...ic} />, render: () => <Tokens /> },
        { value: "pools", label: "Pools", icon: <IconPackages {...ic} />, render: () => <Pools /> },
        { value: "realms", label: "Realms", icon: <IconWorld {...ic} />, render: () => <Realms /> },
        { value: "firewall", label: "Firewall", icon: <IconFlame {...ic} />, render: () => <FirewallPanel scope={{ kind: "cluster" }} />, section: "Firewall" },
        { value: "fwgroups", label: "Security groups", icon: <IconStack2 {...ic} />, render: () => <SecurityGroups /> },
        { value: "ipsets", label: "IP sets", icon: <IconListDetails {...ic} />, render: () => <IPSets /> },
      ]}
    />
  );
}
