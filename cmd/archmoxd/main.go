// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Command archmoxd is the single server binary:
//
//	archmoxd daemon   privileged API daemon (root; archmoxd.service)
//	archmoxd proxy    unprivileged front proxy (user archmox; archmox-proxy.service)
//	archmoxd routes   print registered API routes (drift check vs api/openapi.yaml)
//	archmoxd check    validate /etc/archmox/archmox.yaml and host prerequisites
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
	"syscall"
	"time"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/adopt"
	"archmox.dev/archmox/internal/apply"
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
	_ = fs.Parse(os.Args[2:])

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "version":
		fmt.Printf("archmoxd %s (%s) api %s\n", version.Version, version.Commit, version.APIVersion)
		return
	case "check":
		_, err = config.Load(*cfgPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, config.FormatError(err))
			os.Exit(1)
		}
		fmt.Println("config OK")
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
	fmt.Fprintln(os.Stderr, "usage: archmoxd daemon|proxy|routes|check|version [--config path]")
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
	log.Info("archmoxd started", "node", cfg.Node.Name, "socket", cfg.Listen.Socket, "version", version.Version)
	return srv.ServeUnix(ctx, cfg.Listen.Socket)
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
	clusterMod := cluster.NewModule()
	storageMod := storage.NewModule()
	networkMod := network.NewModule()
	vmMod := vm.NewModule(storageMod.Manager(), networkMod.Resolver(), clusterMod.Service())
	ctMod := ct.NewModule(storageMod.Manager(), networkMod.Resolver(), clusterMod.Service())
	adoptMod := adopt.NewModule(vmMod.Driver(), storageMod.Manager(), networkMod.Resolver(), clusterMod.Service())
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
		system.NewModule(), accessMod, clusterMod, host.NewModule(),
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
