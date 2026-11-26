// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"strings"
	"testing"
)

func TestBackupXML(t *testing.T) {
	live := `<domain type='kvm'><name>vm-100</name><devices>
<disk type='file' device='disk'><driver name='qemu' type='qcow2'/><source file='/s/vm-100-disk-0.qcow2'/><target dev='vda' bus='virtio'/></disk>
<disk type='file' device='disk'><source file='/s/vm-100-disk-1.raw'/><target dev='sda' bus='scsi'/></disk>
<disk type='file' device='cdrom'><source file='/s/ci.raw'/><target dev='sdb' bus='sata'/><readonly/></disk>
</devices></domain>`
	x, err := backupXML(live, map[string]string{"virtio0": "/b/virtio0.qcow2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<domainbackup mode="push">`, `<disk name="vda" backup="yes" type="file">`, `<driver type="qcow2"/>`, `<target file="/b/virtio0.qcow2"/>`,
		`<disk name="sda" backup="no"/>`, `<disk name="sdb" backup="no"/>`} {
		if !strings.Contains(strings.ReplaceAll(x, "'", `"`), want) {
			t.Errorf("missing %s in\n%s", want, x)
		}
	}
	if _, err := backupXML(live, map[string]string{"virtio1": "/b/x.qcow2"}); err == nil {
		t.Fatal("a disk that is not attached must be an error")
	}
}
