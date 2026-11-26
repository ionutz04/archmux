// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package api

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// StorageIDRe matches storage IDs ("local", "libvirt-images", "nfs1").
	StorageIDRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	// NodeNameRe matches node names (lowercased short hostnames).
	NodeNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// NetworkIDRe matches network IDs (interface names or libvirt network names).
	NetworkIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$|^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	// UserIDRe matches "name@realm"; name may itself contain '@' (Tailscale logins).
	UserIDRe = regexp.MustCompile(`^[^\s:!/]{1,128}@(pam|local|tailscale)$`)
	// TokenIDRe matches the short token id.
	TokenIDRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
)

// ParseVMID parses and range-checks a VMID.
func ParseVMID(s string) (VMID, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, BadRequest("invalid vmid %q", s)
	}
	v := VMID(n)
	if v < MinVMID || v > MaxVMID {
		return 0, BadRequest("vmid %d out of range %d..%d", n, MinVMID, MaxVMID)
	}
	return v, nil
}

func (v VMID) String() string { return strconv.Itoa(int(v)) }

// VolID is "storage:volname". volname layout is storage-type specific; for
// file storages it is "<vmid>/<file>" for images (e.g. "local:100/vm-100-disk-0.qcow2"),
// "iso/<file>", "vztmpl/<file>", "backup/<file>", "snippets/<file>".
// The pseudo-storage "path" ("path:/var/lib/libvirt/images/x.qcow2") marks
// adopted images outside any archmox storage.
type VolID struct {
	Storage string
	Name    string
}

const PathStorage = "path"

func ParseVolID(s string) (VolID, error) {
	i := strings.IndexByte(s, ':')
	if i <= 0 || i == len(s)-1 {
		return VolID{}, BadRequest("invalid volume id %q (want storage:volname)", s)
	}
	v := VolID{Storage: s[:i], Name: s[i+1:]}
	if v.Storage != PathStorage && !StorageIDRe.MatchString(v.Storage) {
		return VolID{}, BadRequest("invalid storage id in volume id %q", s)
	}
	if v.Storage == PathStorage && !strings.HasPrefix(v.Name, "/") {
		return VolID{}, BadRequest("path volume id must be absolute: %q", s)
	}
	return v, nil
}

func (v VolID) String() string { return v.Storage + ":" + v.Name }

// FormatUPID builds a task id. seq disambiguates tasks started in the same second.
func FormatUPID(node string, start time.Time, seq uint32, typ, id, user string) UPID {
	return UPID(fmt.Sprintf("UPID:%s:%08X:%08X:%s:%s:%s:", node, start.Unix(), seq, typ, id, user))
}

// ParsedUPID is the decoded form of a UPID.
type ParsedUPID struct {
	Node  string
	Start time.Time
	Seq   uint32
	Type  string
	ID    string
	User  string
}

func ParseUPID(u UPID) (ParsedUPID, error) {
	parts := strings.Split(string(u), ":")
	// "UPID", node, start, seq, type, id, user, "" (trailing colon)
	if len(parts) != 8 || parts[0] != "UPID" || parts[7] != "" {
		return ParsedUPID{}, BadRequest("invalid UPID %q", u)
	}
	start, err := strconv.ParseInt(parts[2], 16, 64)
	if err != nil {
		return ParsedUPID{}, BadRequest("invalid UPID start time %q", u)
	}
	seq, err := strconv.ParseUint(parts[3], 16, 32)
	if err != nil {
		return ParsedUPID{}, BadRequest("invalid UPID sequence %q", u)
	}
	return ParsedUPID{
		Node:  parts[1],
		Start: time.Unix(start, 0).UTC(),
		Seq:   uint32(seq),
		Type:  parts[4],
		ID:    parts[5],
		User:  parts[6],
	}, nil
}
