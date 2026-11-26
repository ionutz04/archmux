# archmox.platform

Ansible collection for archmox. Owned by WP-ansible; see `docs/WORKPLAN.md`
and `skills/archmox-ansible/SKILL.md` in the archmox repo.

- role `archmox_node`: install the locally built package, write `/etc/archmox/archmox.yaml`, enable services.
- module `archmox_apply`: declarative reconcile through `POST /api/v1/apply` (check mode = dry run).
- planned modules: `archmox_vm`, `archmox_ct`, `archmox_storage`, `archmox_volume`, `archmox_network`, `archmox_user`,
  `archmox_acl`, `archmox_token`, `archmox_cluster_node`, `archmox_adopt`, `archmox_info`.

Connection: modules run on the archmox node (become: true) and use the daemon socket
`/run/archmox/archmoxd.sock` (identity root@pam via SO_PEERCRED). Alternatively pass
`api_url: https://<node>.<tailnet>.ts.net:8006` and `api_token: user@realm!id=secret`.
