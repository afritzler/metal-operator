// SPDX-FileCopyrightText: 2025 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	metalv1alpha1 "github.com/ironcore-dev/metal-operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	serverSystemUUIDIndexField = "spec.systemUUID"
	serverRefField             = "spec.serverRef.name"
	serverClaimRefField        = "spec.serverClaimRef"
	bmcRefField                = "spec.bmcRef.name"
)

func RegisterIndexFields(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &metalv1alpha1.Server{}, serverSystemUUIDIndexField, func(rawObj client.Object) []string {
		server, ok := rawObj.(*metalv1alpha1.Server)
		if !ok {
			return nil
		}
		if server.Spec.SystemUUID == "" {
			return nil
		}
		return []string{server.Spec.SystemUUID}
	}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &metalv1alpha1.Server{}, serverClaimRefField, func(rawObj client.Object) []string {
		server, ok := rawObj.(*metalv1alpha1.Server)
		if !ok {
			return nil
		}
		if ref := server.Spec.ServerClaimRef; ref != nil {
			return []string{(client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}).String()}
		}
		return nil
	}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &metalv1alpha1.ServerClaim{}, serverRefField, func(rawObj client.Object) []string {
		claim, ok := rawObj.(*metalv1alpha1.ServerClaim)
		if !ok {
			return nil
		}
		if claim.Spec.ServerRef != nil {
			return []string{claim.Spec.ServerRef.Name}
		}
		return nil
	}); err != nil {
		return err
	}

	if err := indexer.IndexField(ctx, &metalv1alpha1.Server{}, bmcRefField, func(rawObj client.Object) []string {
		server, ok := rawObj.(*metalv1alpha1.Server)
		if !ok {
			return nil
		}
		if server.Spec.BMCRef == nil {
			return nil
		}
		return []string{server.Spec.BMCRef.Name}
	}); err != nil {
		return err
	}

	return nil
}
