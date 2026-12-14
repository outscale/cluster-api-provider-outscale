/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package controllers

import (
	"context"
	"fmt"

	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	"github.com/outscale/cluster-api-provider-outscale/cloud/services"
	"github.com/outscale/cluster-api-provider-outscale/cloud/tenant"
	"github.com/outscale/osc-sdk-go/v3/pkg/profile"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func getTenant(ctx context.Context, cl client.Client, c services.Servicer, cluster *infrastructurev1beta2.OscCluster, creds *infrastructurev1beta2.OscCredentials) (tenant.Tenant, error) {
	logger := log.FromContext(ctx).V(4)
	switch {
	case creds != nil && creds.FromFile != "":
		logger.Info("Using tenant from file", "file", creds.FromFile, "profile", creds.Profile)
		return tenant.FromFile(creds.FromFile, creds.Profile)
	case creds != nil && creds.FromSecret != "":
		ns := creds.Namespace
		if ns == "" {
			ns = cluster.Namespace
		}
		logger.Info("Using tenant from secret", "secret", creds.FromSecret, "namespace", ns)
		return getTenantFromSecret(ctx, cl, creds.FromSecret, ns)
	default:
		logger.Info("Using default tenant")
		return c.DefaultTenant()
	}
}

func getTenantFromSecret(ctx context.Context, cl client.Client, name, ns string) (tenant.Tenant, error) {
	var secret corev1.Secret
	err := cl.Get(ctx, client.ObjectKey{
		Name:      name,
		Namespace: ns,
	}, &secret)
	if err != nil {
		return nil, fmt.Errorf("tenant from secret: %w", err)
	}
	p, err := profile.NewWith(func(o *profile.Options) error {
		o.Overrides.AccessKey = string(secret.Data["access_key"])
		o.Overrides.SecretKey = string(secret.Data["secret_key"])
		o.Overrides.Region = string(secret.Data["region"])
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("tenant from secret: %w", err)
	}
	return tenant.FromProfile(p)
}
