// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

// `archmox storage ...` (pvesm-like) and `archmox disk ...`. Owned by WP-storage.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

func init() {
	Register(storageCmd)
	Register(diskCmd)
}

// storageFlags are the definition fields settable from the command line.
type storageFlags struct {
	path, content, nodes, vgname, thinpool, server, export, options, pool, format string
	nocow, shared, disabled                                                       bool
	del                                                                           string
	digest                                                                        string
}

func (f *storageFlags) add(cmd *cobra.Command, update bool) {
	fl := cmd.Flags()
	fl.StringVar(&f.path, "path", "", "base path (dir, btrfs) or mount point (nfs)")
	fl.StringVar(&f.content, "content", "", "comma-separated content types: images,rootdir,iso,vztmpl,backup,snippets,import")
	fl.StringVar(&f.nodes, "nodes", "", "comma-separated node restriction (empty: all nodes)")
	fl.StringVar(&f.vgname, "vgname", "", "LVM volume group (lvmthin)")
	fl.StringVar(&f.thinpool, "thinpool", "", "LVM thin pool (lvmthin)")
	fl.StringVar(&f.server, "server", "", "NFS server (nfs)")
	fl.StringVar(&f.export, "export", "", "NFS export path (nfs)")
	fl.StringVar(&f.options, "options", "", "NFS mount options (nfs)")
	fl.StringVar(&f.pool, "pool", "", "ZFS pool (zfspool)")
	fl.StringVar(&f.format, "format", "", "default image format (qcow2, raw, vmdk)")
	fl.BoolVar(&f.nocow, "nocow", false, "set nodatacow on images/ (dir storage on btrfs; default: auto)")
	fl.BoolVar(&f.shared, "shared", false, "storage is shared between nodes")
	fl.BoolVar(&f.disabled, "disabled", false, "disable the storage")
	if update {
		fl.StringVar(&f.del, "delete", "", "comma-separated fields to unset")
		fl.StringVar(&f.digest, "digest", "", "only update if the definition still has this digest")
	}
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// body returns the JSON fields whose flags were given.
func (f *storageFlags) body(cmd *cobra.Command) map[string]any {
	b := map[string]any{}
	set := func(flag, key string, v any) {
		if cmd.Flags().Changed(flag) {
			b[key] = v
		}
	}
	set("path", "path", f.path)
	set("content", "content", splitList(f.content))
	set("nodes", "nodes", splitList(f.nodes))
	set("vgname", "vgname", f.vgname)
	set("thinpool", "thinpool", f.thinpool)
	set("server", "server", f.server)
	set("export", "export", f.export)
	set("options", "options", f.options)
	set("pool", "pool", f.pool)
	set("format", "format", f.format)
	set("nocow", "nocow", f.nocow)
	set("shared", "shared", f.shared)
	set("disabled", "disabled", f.disabled)
	set("delete", "delete", splitList(f.del))
	set("digest", "digest", f.digest)
	return b
}

// splitVolID returns the storage of a volid.
func splitVolID(volid string) (string, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return "", err
	}
	return v.Storage, nil
}

func storageCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "storage", Aliases: []string{"pvesm"}, Short: "manage storages and volumes (pvesm-like)"}

	cmd.AddCommand(&cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "list storage definitions", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var out []api.StorageConfig
			if err := a.Do(c.Context(), "GET", "/storage", nil, &out); err != nil {
				return err
			}
			return a.Print(out, "storage", "type", "content", "path", "nodes", "disabled")
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "get <storage>", Short: "show a storage definition", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			var out api.StorageConfig
			if err := a.Do(c.Context(), "GET", "/storage/"+esc(args[0]), nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})

	var statusContent string
	status := &cobra.Command{
		Use: "status", Short: "storage status (usage) on the local node", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			p := "/nodes/" + esc(node) + "/storage"
			if statusContent != "" {
				p += "?content=" + url.QueryEscape(statusContent)
			}
			var out []api.StorageStatus
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, "storage", "type", "active", "enabled", "total", "used", "avail", "error")
		},
	}
	status.Flags().StringVar(&statusContent, "content", "", "only storages allowing this content type")
	cmd.AddCommand(status)

	var af storageFlags
	add := &cobra.Command{
		Use: "add <type> <storage>", Short: "create a storage definition (dir, btrfs, lvmthin, nfs, zfspool)", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			b := af.body(c)
			b["type"], b["storage"] = args[0], args[1]
			if _, ok := b["content"]; !ok {
				b["content"] = defaultContent(args[0])
			}
			var out api.StorageConfig
			if err := a.Do(c.Context(), "POST", "/storage", b, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}
	af.add(add, false)
	cmd.AddCommand(add)

	var sf storageFlags
	set := &cobra.Command{
		Use: "set <storage>", Short: "update a storage definition", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			var out map[string]any
			if err := a.Do(c.Context(), "PUT", "/storage/"+esc(args[0]), sf.body(c), &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}
	sf.add(set, true)
	cmd.AddCommand(set)

	cmd.AddCommand(&cobra.Command{
		Use: "remove <storage>", Aliases: []string{"rm"}, Short: "remove a storage definition (data is kept)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return a.Do(c.Context(), "DELETE", "/storage/"+esc(args[0]), nil, nil)
		},
	})

	var contentType, contentVMID string
	content := &cobra.Command{
		Use: "content <storage>", Short: "list volumes of a storage", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			q := url.Values{}
			if contentType != "" {
				q.Set("content", contentType)
			}
			if contentVMID != "" {
				q.Set("vmid", contentVMID)
			}
			p := "/nodes/" + esc(node) + "/storage/" + esc(args[0]) + "/content"
			if len(q) > 0 {
				p += "?" + q.Encode()
			}
			var out []api.Volume
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, "volid", "content", "format", "size", "vmid", "parent")
		},
	}
	content.Flags().StringVar(&contentType, "content", "", "content type filter")
	content.Flags().StringVar(&contentVMID, "vmid", "", "VMID filter")
	cmd.AddCommand(content)

	var allocName, allocFormat string
	alloc := &cobra.Command{
		Use: "alloc <storage> <vmid> <size>", Short: "allocate a volume (size like 32G)", Args: cobra.ExactArgs(3),
		RunE: func(c *cobra.Command, args []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			vmid, err := api.ParseVMID(args[1])
			if err != nil {
				return err
			}
			b := map[string]any{"vmid": vmid, "size": args[2]}
			if allocName != "" {
				b["filename"] = allocName
			}
			if allocFormat != "" {
				b["format"] = allocFormat
			}
			var out map[string]string
			if err := a.Do(c.Context(), "POST", "/nodes/"+esc(node)+"/storage/"+esc(args[0])+"/content", b, &out); err != nil {
				return err
			}
			if a.Output == OutputTable {
				fmt.Fprintln(a.Out, out["volid"])
				return nil
			}
			return a.Print(out)
		},
	}
	alloc.Flags().StringVar(&allocName, "name", "", "volume name (default: next free vm-<vmid>-disk-<n>)")
	alloc.Flags().StringVar(&allocFormat, "format", "", "qcow2, raw, vmdk or subvol")
	cmd.AddCommand(alloc)

	volPath := func(c *cobra.Command, volid string) (string, error) {
		st, err := splitVolID(volid)
		if err != nil {
			return "", err
		}
		node, err := a.LocalNode(c.Context())
		if err != nil {
			return "", err
		}
		return "/nodes/" + esc(node) + "/storage/" + esc(st) + "/content/" + esc(volid), nil
	}
	cmd.AddCommand(&cobra.Command{
		Use: "volume <volid>", Short: "show a volume", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := volPath(c, args[0])
			if err != nil {
				return err
			}
			var out api.Volume
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "free <volid>", Short: "delete a volume", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := volPath(c, args[0])
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "DELETE", p, nil)
		},
	})
	var notes string
	var protect bool
	annotate := &cobra.Command{
		Use: "annotate <volid>", Short: "set notes or protection of a volume", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := volPath(c, args[0])
			if err != nil {
				return err
			}
			b := map[string]any{}
			if c.Flags().Changed("notes") {
				b["notes"] = notes
			}
			if c.Flags().Changed("protected") {
				b["protected"] = protect
			}
			var out map[string]any
			if err := a.Do(c.Context(), "PUT", p, b, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}
	annotate.Flags().StringVar(&notes, "notes", "", "notes text (empty removes)")
	annotate.Flags().BoolVar(&protect, "protected", false, "protect against deletion")
	cmd.AddCommand(annotate)

	var upContent, upSum, upAlgo, upName string
	upload := &cobra.Command{
		Use: "upload <storage> <file>", Short: "upload an ISO, container template, snippet or import file", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			name := upName
			if name == "" {
				name = filepath.Base(args[1])
			}
			upid, err := a.uploadFile(c.Context(), "/nodes/"+esc(node)+"/storage/"+esc(args[0])+"/upload", args[1], name,
				map[string]string{"content": upContent, "checksum": upSum, "checksum_algorithm": upAlgo})
			if err != nil {
				return err
			}
			return a.FinishTask(c.Context(), upid)
		},
	}
	upload.Flags().StringVar(&upContent, "content", "iso", "iso, vztmpl, snippets or import")
	upload.Flags().StringVar(&upSum, "checksum", "", "expected checksum (hex)")
	upload.Flags().StringVar(&upAlgo, "checksum-algorithm", "", "sha256 (default) or sha512")
	upload.Flags().StringVar(&upName, "filename", "", "target file name (default: the local name)")
	cmd.AddCommand(upload)

	var dlContent, dlSum, dlAlgo, dlName string
	download := &cobra.Command{
		Use: "download <storage> <url>", Short: "download a file from a URL into a storage", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			name := dlName
			if name == "" {
				u, err := url.Parse(args[1])
				if err != nil {
					return err
				}
				name = filepath.Base(u.Path)
			}
			b := map[string]any{"url": args[1], "filename": name, "content": dlContent}
			if dlSum != "" {
				b["checksum"] = dlSum
			}
			if dlAlgo != "" {
				b["checksum_algorithm"] = dlAlgo
			}
			return a.RunTask(c.Context(), "POST", "/nodes/"+esc(node)+"/storage/"+esc(args[0])+"/download-url", b)
		},
	}
	download.Flags().StringVar(&dlContent, "content", "iso", "iso, vztmpl or import")
	download.Flags().StringVar(&dlSum, "checksum", "", "expected checksum (hex)")
	download.Flags().StringVar(&dlAlgo, "checksum-algorithm", "", "sha256 (default) or sha512")
	download.Flags().StringVar(&dlName, "filename", "", "target file name (default: from the URL)")
	cmd.AddCommand(download)

	scan := &cobra.Command{Use: "scan", Short: "scan for storage sources"}
	scan.AddCommand(&cobra.Command{
		Use: "nfs <server>", Short: "list the exports of an NFS server", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			var out []map[string]string
			if err := a.Do(c.Context(), "GET", "/nodes/"+esc(node)+"/scan/nfs?server="+url.QueryEscape(args[0]), nil, &out); err != nil {
				return err
			}
			return a.Print(out, "path", "options")
		},
	})
	cmd.AddCommand(scan)
	return cmd
}

func defaultContent(typ string) []string {
	switch typ {
	case "lvmthin", "zfspool":
		return []string{"images", "rootdir"}
	case "nfs":
		return []string{"images", "iso"}
	}
	return []string{"images", "rootdir", "iso", "vztmpl", "backup", "snippets"}
}

// uploadFile streams file as multipart/form-data and returns the task.
func (a *App) uploadFile(ctx context.Context, path, file, name string, fields map[string]string) (api.UPID, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		var err error
		defer func() { pw.CloseWithError(err) }()
		for k, v := range fields { // fields first so the daemon knows the target early
			if v != "" {
				if err = mw.WriteField(k, v); err != nil {
					return
				}
			}
		}
		var part io.Writer
		if part, err = mw.CreateFormFile("filename", name); err != nil {
			return
		}
		if _, err = io.Copy(part, f); err != nil {
			return
		}
		err = mw.Close()
	}()
	cl := a.Client()
	base := "http://archmoxd"
	tr := &http.Transport{}
	if cl.BaseURL != "" {
		base = cl.BaseURL
	} else {
		sock := cl.Socket
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/api/v1"+path, pr)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if cl.Token != "" {
		req.Header.Set("Authorization", auth.TokenAuthPref+cl.Token)
	}
	if cl.BaseURL != "" {
		req.Header.Set("X-Requested-With", "archmox")
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var e api.Error
		if json.Unmarshal(data, &e) == nil && e.Code != "" {
			return "", &e
		}
		return "", fmt.Errorf("upload: %s", resp.Status)
	}
	var ref api.TaskRef
	if err := json.Unmarshal(data, &ref); err != nil || ref.UPID == "" {
		return "", fmt.Errorf("upload: no task returned")
	}
	return ref.UPID, nil
}

func diskCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "disk", Short: "list and prepare block devices"}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "list disks", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			var out []map[string]any
			if err := a.Do(c.Context(), "GET", "/nodes/"+esc(node)+"/disks/list", nil, &out); err != nil {
				return err
			}
			return a.Print(out, "devpath", "type", "size", "model", "used")
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "smart <disk>", Short: "SMART data (smartctl -j)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			var out any
			if err := a.Do(c.Context(), "GET", "/nodes/"+esc(node)+"/disks/smart?disk="+url.QueryEscape(args[0]), nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})
	for _, op := range []struct{ name, short string }{
		{"wipe", "erase all signatures and partitions of a disk"},
		{"initgpt", "write an empty GPT partition table"},
		{"lvmthin", "create a VG and thin pool named --name on the disk"},
		{"directory", "partition, format and mount the disk under /mnt/archmox/<name>"},
	} {
		var confirm, name, fs string
		var addStorage bool
		sub := &cobra.Command{
			Use: op.name + " <disk>", Short: op.short + " (destructive; needs --confirm <disk>)", Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				node, err := a.LocalNode(c.Context())
				if err != nil {
					return err
				}
				b := map[string]any{"disk": args[0], "confirm": confirm}
				if name != "" {
					b["name"] = name
				}
				if fs != "" {
					b["filesystem"] = fs
				}
				if addStorage {
					b["add_storage"] = true
				}
				return a.RunTask(c.Context(), "POST", "/nodes/"+esc(node)+"/disks/"+op.name, b)
			},
		}
		opName := op.name
		sub.Flags().StringVar(&confirm, "confirm", "", "repeat the disk path to confirm")
		if opName == "lvmthin" || opName == "directory" {
			sub.Flags().StringVar(&name, "name", "", "VG/thin pool or storage name")
			sub.Flags().BoolVar(&addStorage, "add-storage", false, "also add a storage definition")
		}
		if opName == "directory" {
			sub.Flags().StringVar(&fs, "filesystem", "ext4", "ext4, xfs or btrfs")
		}
		cmd.AddCommand(sub)
	}
	return cmd
}
