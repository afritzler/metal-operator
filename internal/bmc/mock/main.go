// SPDX-FileCopyrightText: 2025 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/ironcore-dev/metal-operator/internal/bmc/mock/server"
	ctrl "sigs.k8s.io/controller-runtime"
)

func main() {
	var addr string
	flag.StringVar(&addr, "addr", ":8000", "Address for the mock Redfish server to listen on (e.g. :8000)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := zap.Options{
		Development: true,
	}

	log := ctrl.Log.WithName("RedfishMockServer")
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	srv := server.NewMockServer(log, addr)

	if err := srv.Start(ctx); err != nil {
		log.Error(err, "Failed to start mock server")
		return
	}

	log.Info("Mock server stopped")
}
