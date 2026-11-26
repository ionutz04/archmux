// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"strings"
	"testing"

	"archmox.dev/archmox/internal/api"
)

// virDomainSetMetadata needs the element without namespace declaration and
// prefixes (libvirt 12.8 fails with "failed to create a new XML namespace"
// otherwise); the real call is covered by internal/adopt's integration test.
func TestSetMetadataXML(t *testing.T) {
	el := metadataElement(&api.VMConfig{VMID: 100, Node: "n1", Libvirt: api.LibvirtBinding{Adopted: true}}, &renderEnv{Cluster: "c1"})
	el.DelAttr(mdXMLNS)
	got := setMetadataXML(el.String())
	if strings.Contains(got, "xmlns") || strings.Contains(got, mdPrefix+":") {
		t.Fatalf("namespace or prefix left: %s", got)
	}
	for _, want := range []string{"<guest>", "<vmid>100</vmid>", "<node>n1</node>", "<cluster>c1</cluster>", "<adopted>true</adopted>", "</guest>"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if _, err := ParseXML(got); err != nil {
		t.Fatal(err)
	}
}
