// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Command archmoxd is the single server binary:
//
//	archmoxd daemon   privileged API daemon (root; archmoxd.service)
//	archmoxd proxy    unprivileged front proxy (user archmox; archmox-proxy.service)
//	archmoxd routes   print registered API routes (drift check vs api/openapi.yaml)
//	archmoxd check    validate /etc/archmox/archmox.yaml and host prerequisites
//	archmoxd tsserve up|down   publish/unpublish the proxy socket with tailscale serve
//	archmoxd version
//
// Module wiring is complete here; work packages fill in their modules and
// do not need to edit this file (see docs/WORKPLAN.md).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/daemon"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/adopt"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/backup"
	"archmox.dev/archmox/internal/cluster"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/ct"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/firewall"
	"archmox.dev/archmox/internal/host"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/proxy"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/version"
	"archmox.dev/archmox/internal/vm"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "config file")
	rest := os.Args[2:]
	var subArg string
	if os.Args[1] == "tsserve" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		subArg, rest = rest[0], rest[1:]
	}
	_ = fs.Parse(rest)

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "version":
		fmt.Printf("archmoxd %s (%s) api %s\n", version.Version, version.Commit, version.APIVersion)
		return
	case "check":
		os.Exit(runCheck(*cfgPath))
	case "tsserve":
		var cfg *config.Config
		if cfg, err = config.Load(*cfgPath); err == nil {
			var msg string
			if msg, err = tsserve(ctx, cfg, subArg, tailscaleCLI); err == nil {
				fmt.Println(msg)
			}
		}
	case "proxy":
		var cfg *config.Config
		if cfg, err = config.Load(*cfgPath); err == nil {
			err = proxy.Run(ctx, cfg, log)
		}
	case "daemon", "routes":
		err = runDaemon(ctx, *cfgPath, log, os.Args[1] == "routes")
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: archmoxd daemon|proxy|routes|check|version|tsserve up|down [--config path]")
}

// runCheck validates the config and prints the host prerequisite checks.
// Exit status 1 for an invalid config or a check in state error/missing.
func runCheck(path string) int {
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, config.FormatError(err))
		return 1
	}
	fmt.Println("config OK")
	code := 0
	for _, c := range host.Prereqs(cfg, host.HostEnv()) {
		fmt.Printf("%-8s %-15s %s\n", c.Status, c.ID, c.Message)
		if c.Fix != "" && c.Status != host.CheckOK {
			fmt.Printf("%-8s %-15s fix: %s\n", "", "", c.Fix)
		}
		if c.Status == host.CheckError || c.Status == host.CheckMissing {
			code = 1
		}
	}
	return code
}

func runDaemon(ctx context.Context, cfgPath string, log *slog.Logger, routesOnly bool) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return errors.New(config.FormatError(err))
	}
	log = newLogger(cfg.Log.Level)
	if routesOnly {
		// Route listing needs no state: use an in-memory store and a
		// throwaway task directory so it works as any user.
		dir, err := os.MkdirTemp("", "archmoxd-routes-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		cfg.Paths.StateDir = dir
		srv, closeFn, err := buildServer(ctx, cfg, store.NewMemory(), slog.New(slog.DiscardHandler))
		if err != nil {
			return err
		}
		defer closeFn()
		for _, rt := range srv.Routes() {
			fmt.Printf("%-6s %s%s\n", rt.Method, server.Prefix, rt.Pattern)
		}
		return nil
	}
	st, err := cluster.OpenStore(ctx, cfg, log)
	if err != nil {
		return err
	}
	srv, closeFn, err := buildServer(ctx, cfg, st, log)
	if err != nil {
		return err
	}
	defer closeFn()
	if err := srv.Start(ctx); err != nil {
		return err
	}
	defer srv.Stop(context.Background())
	srv.Ready = func() {
		log.Info("archmoxd started", "node", cfg.Node.Name, "socket", cfg.Listen.Socket, "version", version.Version)
		_, _ = daemon.SdNotify(false, daemon.SdNotifyReady)
	}
	go reloadOnHUP(ctx, cfgPath, srv, log)
	return srv.ServeUnix(ctx, cfg.Listen.Socket)
}

// reloadOnHUP re-reads the config on SIGHUP (systemctl reload archmoxd)
// and hands it to the modules. Node-local keys need a restart.
func reloadOnHUP(ctx context.Context, path string, srv *server.Server, log *slog.Logger) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
		}
		_, _ = daemon.SdNotify(false, daemon.SdNotifyReloading)
		cfg, err := config.Load(path)
		if err != nil {
			log.Error("reload: config invalid, keeping the running configuration", "err", config.FormatError(err))
		} else if err := srv.Reload(ctx, cfg); err != nil {
			log.Error("reload", "err", err)
		} else {
			log.Info("configuration reloaded")
		}
		_, _ = daemon.SdNotify(false, daemon.SdNotifyReady)
	}
}

// buildServer wires every module into a server and runs Init (which
// registers all routes). closeFn releases the task manager.
func buildServer(ctx context.Context, cfg *config.Config, st store.Store, log *slog.Logger) (*server.Server, func(), error) {
	bus := events.NewBus()
	tm, err := tasks.Open(tasks.Options{
		Dir:        cfg.StateFile("tasks"),
		Node:       cfg.Node.Name,
		MaxWorkers: cfg.Tasks.MaxWorkers,
		KeepFor:    cfg.Tasks.KeepFor.D(),
		Store:      st,
		Events:     bus,
		Log:        log,
	})
	if err != nil {
		return nil, nil, err
	}
	closeFn := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = tm.Close(cctx)
	}

	// Leaf modules first; constructors receive the consumer contracts of the
	// modules they depend on. The accessors return nil until a work package
	// implements them; dependents must tolerate nil during development.
	accessMod := access.NewModule()
	sysMod := system.NewModule()
	hostMod := host.NewModule()
	sysMod.AddResourceSource(hostMod.Resources)
	clusterMod := cluster.NewModule()
	storageMod := storage.NewModule()
	networkMod := network.NewModule()
	vmMod := vm.NewModule(storageMod.Manager(), networkMod.Resolver(), clusterMod.Service())
	ctMod := ct.NewModule(storageMod.Manager(), networkMod.Resolver(), clusterMod.Service())
	adoptMod := adopt.NewModule(vmMod.Driver(), storageMod.Manager(), networkMod.Resolver(), clusterMod.Service())
	hostMod.SetGuests(vmMod.Driver(), ctMod.Driver(), storageMod.Local())
	backupMod := backup.NewModule(vmMod.Driver(), ctMod.Driver(), storageMod.Manager())

	deps := &server.Deps{
		Config: cfg,
		Node:   cfg.Node.Name,
		Store:  st,
		Tasks:  tm,
		Events: bus,
		RBAC:   accessMod,
		Apply:  apply.NewRegistry(),
		Log:    log,
	}
	srv := server.New(deps, accessMod,
		sysMod, accessMod, clusterMod, hostMod,
		storageMod, networkMod, firewall.NewModule(),
		vmMod, ctMod, adoptMod, backupMod,
	)
	if u, err := user.Lookup("archmox"); err == nil {
		if uid, err := strconv.Atoi(u.Uid); err == nil {
			srv.ProxyUID = uid
		}
	}
	if svc := clusterMod.Service(); svc != nil {
		srv.Forward = svc.Forward
	}
	// /cluster/resources: live rows for local guests, storages and networks, then
	// the other members' rows; /cluster/tasks: the other members' tasks.
	// The cluster node exists only after Init, so it is looked up per call.
	sysMod.AddResourceSource(storageResources(cfg.Node.Name, storageMod.Local()))
	sysMod.AddResourceSource(guestResources(st, cfg.Node.Name, vmMod.Driver(), ctMod.Driver()))
	sysMod.AddResourceSource(networkMod.Resources)
	sysMod.SetClusterResourceSource(func(ctx context.Context, p auth.Principal) ([]api.Resource, error) {
		if n := clusterMod.Node(); n != nil {
			return n.RemoteResources(ctx, p)
		}
		return nil, nil
	})
	sysMod.SetClusterTaskSource(func(ctx context.Context, p auth.Principal) ([]api.Task, error) {
		if n := clusterMod.Node(); n != nil {
			return n.RemoteTasks(ctx, p)
		}
		return nil, nil
	})
	if err := srv.Init(ctx); err != nil {
		closeFn()
		return nil, nil, err
	}
	return srv, closeFn, nil
}

// newLogger builds the stderr logger (journald adds timestamps).
func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}
