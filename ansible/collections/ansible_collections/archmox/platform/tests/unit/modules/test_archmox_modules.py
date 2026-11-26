# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
"""Idempotence, check mode and error handling of every module against the fake daemon."""
from ansible_collections.archmox.platform.plugins.modules import (
    archmox_acl, archmox_adopt, archmox_apply, archmox_backup_job, archmox_cluster_node, archmox_ct, archmox_info,
    archmox_network, archmox_storage, archmox_token, archmox_user, archmox_vm, archmox_volume,
)

STORAGE = dict(storage="local", type="dir", path="/var/lib/archmox/storage/local", content=["images", "iso"])

VM = dict(
    vmid=9050, state="started", import_from="local:import/noble.img",
    config=dict(name="amx-test-9050", cpu=dict(cores=2, type="host"), memory=dict(size=2048),
                disks=dict(virtio0=dict(volume="local:0", discard=True)),
                nets=dict(net0=dict(model="virtio", network="default"))),
)


def twice(run_module, mod, **params):
    first = run_module(mod, **params)
    second = run_module(mod, **params)
    return first, second


# ---- apply / storage ----------------------------------------------------
def test_apply_idempotent_and_check(run_module, daemon):
    res = dict(storages=[STORAGE], groups=[dict(groupid="ops")])
    chk = run_module(archmox_apply, check=True, resources=res)
    assert chk["changed"] and not daemon.state.storages          # nothing applied in check mode
    first, second = twice(run_module, archmox_apply, resources=res)
    assert first["changed"] and not second["changed"]
    assert daemon.state.storages["local"]["managed_by"] == "ansible"


def test_apply_rejects_unknown_list(run_module):
    r = run_module(archmox_apply, expect_fail=True, resources=dict(bogus=[]))
    assert "unknown resource" in r["msg"]


def test_storage_present_absent(run_module, daemon):
    first, second = twice(run_module, archmox_storage, **STORAGE)
    assert first["changed"] and not second["changed"]
    chg = run_module(archmox_storage, **dict(STORAGE, content=["images", "iso", "backup"]))
    assert chg["changed"]
    assert run_module(archmox_storage, check=True, storage="local", state="absent")["changed"]
    assert "local" in daemon.state.storages
    assert run_module(archmox_storage, storage="local", state="absent")["changed"]
    assert not run_module(archmox_storage, storage="local", state="absent")["changed"]


# ---- vm -----------------------------------------------------------------
def test_vm_create_idempotent_remove(run_module, daemon):
    chk = run_module(archmox_vm, check=True, **VM)
    assert chk["changed"] and 9050 not in daemon.state.vms
    first = run_module(archmox_vm, **VM)
    assert first["changed"] and first["status"] == "running"
    assert daemon.state.vms[9050]["managed_by"] == "ansible"
    second = run_module(archmox_vm, **VM)
    assert not second["changed"], second
    # reconfigure while running: memory change is pending
    cfg = dict(VM, config=dict(VM["config"], memory=dict(size=4096)))
    third = run_module(archmox_vm, diff=True, **cfg)
    assert third["changed"] and third["needs_restart"]
    assert "memory.size" in third["diff"]["after"]
    # restart_if_pending applies it with a stop+start
    daemon.state.calls[:] = []
    fourth = run_module(archmox_vm, **dict(cfg, restart_if_pending=True))
    assert fourth["changed"]
    assert ("POST", "/nodes/n1/qemu/9050/status/start") in daemon.state.calls
    assert not run_module(archmox_vm, **dict(cfg, restart_if_pending=True))["changed"]
    # stop, then delete
    assert run_module(archmox_vm, vmid=9050, state="stopped")["changed"]
    assert not run_module(archmox_vm, vmid=9050, state="stopped")["changed"]
    assert run_module(archmox_vm, check=True, vmid=9050, state="absent")["changed"]
    assert 9050 in daemon.state.vms
    assert run_module(archmox_vm, vmid=9050, state="absent")["changed"]
    assert not run_module(archmox_vm, vmid=9050, state="absent")["changed"]


def test_vm_lookup_by_name_is_idempotent(run_module, daemon):
    p = dict(state="present", name="web", config=dict(cpu=dict(cores=1)))
    first = run_module(archmox_vm, **p)
    assert first["changed"] and first["vmid"] == 100
    second = run_module(archmox_vm, **p)
    assert not second["changed"] and second["vmid"] == 100


def test_vm_stop_missing_fails(run_module):
    r = run_module(archmox_vm, expect_fail=True, vmid=777, state="stopped")
    assert r["code"] == "not_found"


def test_vm_absent_running_without_force(run_module, daemon):
    run_module(archmox_vm, **VM)
    r = run_module(archmox_vm, expect_fail=True, vmid=9050, state="absent", force=False)
    assert r["code"] == "conflict"


# ---- ct -----------------------------------------------------------------
def test_ct_create_needs_template(run_module):
    r = run_module(archmox_ct, expect_fail=True, vmid=9100, config=dict(hostname="amx-test-9100"))
    assert "ostemplate" in r["msg"]


def test_ct_lifecycle(run_module, daemon):
    p = dict(vmid=9100, state="started", ostemplate="local:vztmpl/x.tar.xz", password="pw",
             config=dict(hostname="amx-test-9100", memory=512, rootfs=dict(volume="local:4")))
    assert run_module(archmox_ct, **p)["changed"]
    assert not run_module(archmox_ct, **p)["changed"]
    assert "password" not in daemon.state.cts[9100]
    assert run_module(archmox_ct, vmid=9100, state="absent")["changed"]


def test_ct_template_in_config(run_module, daemon):
    p = dict(vmid=9101, state="present",
             config=dict(hostname="amx-test-9101", ostemplate="local:vztmpl/x.tar.xz", rootfs=dict(volume="local:4")))
    assert run_module(archmox_ct, **p)["changed"]
    assert not run_module(archmox_ct, **p)["changed"]
    assert run_module(archmox_ct, vmid=9101, state="absent")["changed"]


# ---- volume -------------------------------------------------------------
def test_volume_download_once(run_module, daemon):
    p = dict(storage="local", content="import", filename="noble.img", url="https://example/noble.img",
             checksum="ab" * 32)
    first, second = twice(run_module, archmox_volume, **p)
    assert first["changed"] and not second["changed"]
    assert second["volid"] == "local:import/noble.img"
    posts = [c for c in daemon.state.calls if c[0] == "POST" and c[1].endswith("download-url")]
    assert len(posts) == 1
    assert run_module(archmox_volume, check=True, storage="local", content="import", filename="noble.img",
                      state="absent")["changed"]
    assert run_module(archmox_volume, storage="local", content="import", filename="noble.img", state="absent")["changed"]
    assert daemon.state.volumes == []


def test_volume_absent_when_storage_is_gone(run_module):
    # found live: the cleanup playbook's second run failed with
    # "404 not_found: storage amxtest2 not found"
    r = run_module(archmox_volume, storage="nosuchstore", content="iso", filename="x.iso", state="absent")
    assert not r["changed"]


def test_volume_missing_without_source_fails(run_module):
    r = run_module(archmox_volume, expect_fail=True, storage="local", content="iso", filename="x.iso")
    assert "url or src" in r["msg"]


# ---- network ------------------------------------------------------------
def test_network_bridge_with_apply(run_module, daemon):
    p = dict(id="amxtbr0", type="bridge", autostart=True, cidr="10.99.0.1/24", method="static", apply=True)
    first = run_module(archmox_network, **p)
    assert first["changed"] and first["applied"]
    assert not daemon.state.net_pending
    # confirmed (the netapply task only ends after the confirm; waiting for
    # it first let every apply auto-revert, found live)
    assert daemon.state.net_confirmed == 1 and daemon.state.net_apply is None
    second = run_module(archmox_network, **p)
    assert not second["changed"]
    assert run_module(archmox_network, id="amxtbr0", state="absent")["changed"]
    assert not run_module(archmox_network, id="amxtbr0", state="absent")["changed"]


def test_network_check_mode_changes_nothing(run_module, daemon):
    r = run_module(archmox_network, check=True, id="amxtbr0", type="bridge", apply=True)
    assert r["changed"] and not daemon.state.networks


# ---- users / acl / tokens ----------------------------------------------
def test_user_and_groups(run_module, daemon):
    p = dict(userid="alice@pam", enable=True, groups=["ops"], password="pw")
    first, second = twice(run_module, archmox_user, **p)
    assert first["changed"] and not second["changed"]
    assert "ops" in daemon.state.groups
    assert "pw" not in str(first["changes"])
    assert run_module(archmox_user, userid="alice@pam", state="absent")["changed"]


def test_acl_idempotent(run_module, daemon):
    p = dict(path="/vms", type="group", ugid="ops", roleid="VMUser")
    first, second = twice(run_module, archmox_acl, **p)
    assert first["changed"] and not second["changed"]
    upd = run_module(archmox_acl, **dict(p, propagate=False))
    assert upd["changed"] and len(daemon.state.acl) == 1
    assert run_module(archmox_acl, check=True, state="absent", **p)["changed"]
    assert len(daemon.state.acl) == 1
    assert run_module(archmox_acl, state="absent", **p)["changed"]
    assert not run_module(archmox_acl, state="absent", **p)["changed"]


def test_token_secret_only_on_create(run_module, daemon):
    p = dict(userid="ci@pam", tokenid="deploy", comment="ci")
    first = run_module(archmox_token, **p)
    assert first["changed"] and first["secret"]["value"].startswith("s3cr3t")
    second = run_module(archmox_token, **p)
    assert not second["changed"] and "secret" not in second
    rot = run_module(archmox_token, rotate=True, **p)
    assert rot["changed"] and "secret" in rot
    assert run_module(archmox_token, state="absent", **p)["changed"]


# ---- cluster / adopt / info --------------------------------------------
def test_cluster_node_accept(run_module, daemon):
    daemon.state.pending_nodes.append(dict(id="id-n2", node="n2", state="pending"))
    chk = run_module(archmox_cluster_node, check=True, name="n2")
    assert chk["changed"] and len(daemon.state.members) == 1
    first = run_module(archmox_cluster_node, name="n2")
    assert first["changed"]
    assert not run_module(archmox_cluster_node, name="n2")["changed"]       # already a member
    assert run_module(archmox_cluster_node, name="n2", state="absent")["changed"]
    assert not run_module(archmox_cluster_node, name="n2", state="absent")["changed"]


def test_cluster_node_unknown_fails(run_module):
    r = run_module(archmox_cluster_node, expect_fail=True, name="ghost")
    assert r["code"] == "not_found"


def test_adopt_plan_and_idempotence(run_module, daemon):
    daemon.state.candidates.append(dict(kind="vm", name="ubuntu2204", managed=False, vmid=100, issues=[]))
    plan = run_module(archmox_adopt, check=True, kind="vm", name="ubuntu2204", vmid=100)
    assert plan["changed"] and plan["plan"]["plan"] is True
    assert daemon.state.candidates[0]["managed"] is False
    assert run_module(archmox_adopt, kind="vm", name="ubuntu2204", vmid=100)["changed"]
    assert not run_module(archmox_adopt, kind="vm", name="ubuntu2204", vmid=100)["changed"]


def test_adopt_dry_run_first_and_release(run_module, daemon):
    daemon.state.candidates.append(dict(kind="vm", name="amx-test-9090", managed=False, vmid=9091, issues=[]))
    daemon.state.candidates.append(dict(kind="network", name="amxtest9", managed=False, issues=[]))
    r = run_module(archmox_adopt, kind="vm", name="amx-test-9090")
    assert r["changed"] and r["plan"]["vmid"] == 9091
    # the plan is asked for first, then exactly the planned VMID is adopted
    assert [x.get("dry_run", False) for x in daemon.state.adopt_requests] == [True, False]
    assert daemon.state.adopt_requests[1]["vmid"] == 9091
    wrong = run_module(archmox_adopt, expect_fail=True, kind="vm", name="amx-test-9090", vmid=9095)
    assert "already adopted as VMID 9091" in wrong["msg"]
    assert run_module(archmox_adopt, kind="network", name="amxtest9")["changed"]
    chk = run_module(archmox_adopt, check=True, kind="vm", name="amx-test-9090", state="absent")
    assert chk["changed"] and daemon.state.released == []           # check mode releases nothing
    assert run_module(archmox_adopt, kind="vm", name="amx-test-9090", state="absent")["changed"]
    assert daemon.state.released == [{"vmid": 9091}]                 # the network stays adopted
    assert not run_module(archmox_adopt, kind="vm", name="amx-test-9090", state="absent")["changed"]
    assert run_module(archmox_adopt, kind="network", name="amxtest9", state="absent")["changed"]
    assert daemon.state.released[-1] == {"network": "amxtest9"}


def test_adopt_blocker(run_module, daemon):
    daemon.state.candidates.append(dict(kind="vm", name="x", managed=False,
                                        issues=[dict(severity="blocker", message="transient domain")]))
    r = run_module(archmox_adopt, expect_fail=True, kind="vm", name="x")
    assert "transient domain" in r["msg"]


def test_info(run_module, daemon):
    run_module(archmox_vm, **VM)
    r = run_module(archmox_info, gather=["version", "vms", "networks"])
    assert r["version"]["api"] == "v1"
    assert [v["name"] for v in r["vms"]] == ["amx-test-9050"]
    assert r["changed"] is False


# ---- transport ----------------------------------------------------------
def test_unreachable_socket_message(run_module, tmp_path):
    r = run_module(archmox_info, expect_fail=True, api_socket=str(tmp_path / "nope.sock"))
    assert r["code"] == "unreachable" and "become" in r["msg"]


def test_failed_task_is_reported(run_module, daemon):
    daemon.state.task_status = "error"
    r = run_module(archmox_apply, expect_fail=True, resources=dict(storages=[STORAGE]))
    assert r["code"] == "task_failed"


# ---- backup jobs ----------------------------------------------------------
JOB = dict(id="nightly", schedule="*-*-* 02:30", storage="local", all=True, exclude=[100],
           retention=dict(keep_daily=7, keep_weekly=4), notes_template="{{guestname}}")


def test_backup_job_present_absent(run_module, daemon):
    chk = run_module(archmox_backup_job, check=True, **JOB)
    assert chk["changed"] and "nightly" not in daemon.state.backup_jobs
    first, second = twice(run_module, archmox_backup_job, **JOB)
    assert first["changed"] and not second["changed"]
    job = daemon.state.backup_jobs["nightly"]
    assert job["managed_by"] == "ansible" and job["enabled"] is True and job["retention"]["keep_daily"] == 7
    assert run_module(archmox_backup_job, id="nightly", schedule="weekly")["changed"]
    daemon.state.calls[:] = []
    r = run_module(archmox_backup_job, id="nightly", run_now=True)
    assert r["changed"] and ("POST", "/cluster/backup/nightly/run") in daemon.state.calls
    assert run_module(archmox_backup_job, id="nightly", state="absent")["changed"]
    assert not run_module(archmox_backup_job, id="nightly", state="absent")["changed"]


def test_backup_job_validation(run_module, daemon):
    assert "needs schedule" in run_module(archmox_backup_job, expect_fail=True, id="x", storage="local", all=True)["msg"]
    assert "mutually exclusive" in run_module(archmox_backup_job, expect_fail=True, id="x", all=True, vmids=[1])["msg"]
    assert "keep_forever" in run_module(archmox_backup_job, expect_fail=True, id="x", retention=dict(keep_forever=1))["msg"]
