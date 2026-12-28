package main

import (
	"context"

	"platform/internal/dshremote"
	"platform/internal/kernel"
)

// dshremoteKernelAdapter exposes the typed dshremote service to the kernel
// without making the kernel import the dshremote package. Nil means the
// optional semantic capability is unavailable.
type dshremoteKernelAdapter struct {
	svc *dshremote.Service
}

func (a dshremoteKernelAdapter) Ready() bool { return a.svc != nil && a.svc.Ready() }

func (a dshremoteKernelAdapter) List(ctx context.Context, offset, limit int) (any, error) {
	return a.svc.List(ctx, offset, limit)
}

func (a dshremoteKernelAdapter) Snapshot(ctx context.Context, sessionID string, maxMessages int) (any, error) {
	return a.svc.Snapshot(ctx, sessionID, maxMessages)
}

func dshremoteKernelDeps(svc *dshremote.Service) kernel.DSHRemote {
	if svc == nil {
		return nil
	}
	return dshremoteKernelAdapter{svc: svc}
}
