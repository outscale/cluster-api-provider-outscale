/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package controllers

import (
	"context"
	"fmt"

	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	"github.com/outscale/cluster-api-provider-outscale/cloud/scope"
	"github.com/outscale/cluster-api-provider-outscale/cloud/services/net"
	"github.com/outscale/osc-sdk-go/services/osc/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

type netPeeringScope struct {
	IPRange string
	infrastructurev1beta2.OscNetPeer
	credentials *infrastructurev1beta2.OscCredentials
	spokeSvc    net.Servicer
}

// listNetPeerings builds the list of netpeerings, ensuring that all fields are set in a netPeering.
// * WithNet.NetID if missing - internal or management netpeering
// * WithIPRange if missing - external or management netpeering
// The service to access the netpeering is also configured
func (r *OscClusterReconciler) listNetPeerings(ctx context.Context, clusterScope *scope.ClusterScope, skipInternal bool) ([]netPeeringScope, error) {
	scopes := make([]netPeeringScope, 0, len(clusterScope.GetSpec().NetPeerings)+len(clusterScope.GetSpec().Nets)-1)

	for _, np := range clusterScope.GetSpec().NetPeerings {
		scope := netPeeringScope{
			credentials: np.Credentials,
		}
		switch {
		case np.WithManagement:
			scope.OscNetPeer = infrastructurev1beta2.OscNetPeer{
				NetID:     r.Metadata.NetID,
				AccountID: &r.Metadata.AccountID,
			}
			scopes = append(scopes, scope)
		case np.WithNet != nil:
			scope.OscNetPeer = *np.WithNet
			scopes = append(scopes, scope)
		case np.WithCluster != nil:
			nsn := types.NamespacedName{
				Name:      np.WithCluster.Name,
				Namespace: np.WithCluster.Namespace,
			}
			if nsn.Namespace == "" {
				nsn.Namespace = clusterScope.GetNamespace()
			}
			var peer infrastructurev1beta2.OscCluster
			err := r.Client.Get(ctx, nsn, &peer)
			if err != nil {
				return nil, fmt.Errorf("get peer cluster %q: %w", nsn.Name, err)
			}
			if len(peer.Status.Resources.Net) == 0 {
				return nil, fmt.Errorf("peer cluster %q has no net in status", nsn.Name)
			}
			for ipRange, netId := range peer.Status.Resources.Net {
				nscope := scope
				nscope.IPRange = ipRange
				nscope.OscNetPeer = infrastructurev1beta2.OscNetPeer{
					NetID: netId,
				}
				if nscope.credentials == nil {
					nscope.credentials = peer.Spec.Credentials
					nscope.credentials.Namespace = nsn.Namespace
				}
				scopes = append(scopes, nscope)
			}
		}
	}
	nets := clusterScope.GetNets()
	if len(nets) > 1 && !skipInternal {
		for _, net := range nets[1:] {
			scope := netPeeringScope{
				IPRange: net.IpRange,
			}
			scopes = append(scopes, scope)
		}
	}
	err := r.normalizeNetPeerings(ctx, clusterScope, scopes)
	if err != nil {
		return nil, fmt.Errorf("normalize: %w", err)
	}

	return scopes, nil
}

func (r *OscClusterReconciler) normalizeNetPeerings(ctx context.Context, clusterScope *scope.ClusterScope, scopes []netPeeringScope) error {
	defaultSpokeSvc := r.Cloud.Net(clusterScope.Tenant)
	for i, scope := range scopes {
		if scope.credentials != nil {
			spokeTenant, err := getTenant(ctx, r.Client, r.Cloud, clusterScope.OscCluster, scope.credentials)
			if err != nil {
				return fmt.Errorf("cannot get spoke credentials: %w", err)
			}
			scope.spokeSvc = r.Cloud.Net(spokeTenant)
			if scope.AccountID == nil {
				accountID, err := r.Cloud.Account(spokeTenant).GetAccountID(ctx)
				if err != nil {
					return fmt.Errorf("cannot get spoke account ID: %w", err)
				}
				scope.AccountID = &accountID
			}
		} else {
			scope.spokeSvc = defaultSpokeSvc
		}
		if scope.NetID == "" && scope.IPRange != "" {
			netID, err := r.Tracker.getNetId(ctx, scope.IPRange, clusterScope)
			if err != nil {
				return err
			}
			scope.OscNetPeer = infrastructurev1beta2.OscNetPeer{NetID: netID}
		}
		if scope.IPRange == "" {
			if scope.SubnetID != "" {
				sn, err := scope.spokeSvc.GetSubnet(ctx, scope.SubnetID)
				if err != nil {
					return fmt.Errorf("get spoke subnet: %w", err)
				}
				scope.IPRange = sn.IpRange
			} else {
				n, err := scope.spokeSvc.GetNet(ctx, scope.NetID)
				if err != nil {
					return fmt.Errorf("get spoke net: %w", err)
				}
				scope.IPRange = n.IpRange
			}
		}
		scopes[i] = scope
	}
	return nil
}

// reconcileNetPeering reconcile the NetPeering of the cluster.
func (r *OscClusterReconciler) reconcileNetPeering(ctx context.Context, clusterScope *scope.ClusterScope) Result {
	log := ctrl.LoggerFrom(ctx)
	if clusterScope.GetSpec().UseExisting.Net {
		log.V(4).Info("Not reconciling netPeering for existing net")
		return Result{Status: ResultStatusOK}
	}
	if !clusterScope.NeedReconciliation(infrastructurev1beta2.ReconcilerNetPeering) {
		log.V(4).Info("No need for netPeering reconciliation")
		return Result{Status: ResultStatusOK}
	}
	log.V(4).Info("Reconciling netPeering")

	// hub net for all netPeerings
	netSpec := clusterScope.GetNets()[0]
	hubNetId, err := r.Tracker.getNetId(ctx, netSpec.IpRange, clusterScope)
	if err != nil {
		return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("get hub net: %w", err)}
	}

	svc := r.Cloud.Net(clusterScope.Tenant)
	specs, err := r.listNetPeerings(ctx, clusterScope, false)
	if err != nil {
		return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("normalize: %w", err)}
	}
	for _, spec := range specs {
		if spec.NetID == "" {
			log.V(3).Info("Skipping netpeering without netID")
			continue
		}

		np, err := r.Tracker.getNetPeering(ctx, clusterScope, spec.NetID)
		switch {
		case IsNotFound(err):
		case err != nil:
			return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("get existing: %w", err)}
		case np.State.Name == osc.NetPeeringStateNameActive:
			log.V(4).Info("Found active netPeering", "netID", np.AccepterNet.NetId, "account", np.AccepterNet.AccountId)
			return Result{Status: ResultStatusOK}
		}
		if np == nil || np.State.Name != osc.NetPeeringStateNamePendingAcceptance {
			log.V(3).Info("Creating netPeering", "hub", hubNetId, "spoke", spec.NetID)
			np, err = svc.CreateNetPeering(ctx, hubNetId, spec.NetID, spec.AccountID, clusterScope.GetUID())
			if err != nil {
				return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("cannot create netPeering: %w", err)}
			}
			log.V(2).Info("Created netPeering", "netPeeringId", np.NetPeeringId)
			r.Tracker.setNetPeeringId(clusterScope, spec.NetID, np.NetPeeringId)
			r.Recorder.Eventf(clusterScope.OscCluster, corev1.EventTypeNormal, infrastructurev1beta2.NetPeeringCreatedReason, "NetPeering with %s created", spec.NetID)
		}
		if np.State.Name == osc.NetPeeringStateNamePendingAcceptance {
			log.V(2).Info("Accepting netPeering", "netPeeringId", np.NetPeeringId)
			err = spec.spokeSvc.AcceptNetPeering(ctx, np.NetPeeringId)
			if err != nil {
				return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("cannot accept netPeering: %w", err)}
			}
			r.Recorder.Eventf(clusterScope.OscCluster, corev1.EventTypeNormal, infrastructurev1beta2.NetPeeringCreatedReason, "NetPeering with %s accepted", spec.NetID)
		}
	}
	clusterScope.SetReconciliationGeneration(infrastructurev1beta2.ReconcilerNetPeering)
	return Result{Status: ResultStatusOK}
}

// reconcileDeleteNetPeering reconcile the destruction of the NetPeering of the cluster.
func (r *OscClusterReconciler) reconcileDeleteNetPeering(ctx context.Context, clusterScope *scope.ClusterScope) Result {
	log := ctrl.LoggerFrom(ctx)
	if clusterScope.GetSpec().UseExisting.Net {
		log.V(4).Info("Not deleting existing netPeerings")
		return Result{Status: ResultStatusOK}
	}
	netSpec := clusterScope.GetNets()[0]
	netId, err := r.Tracker.getNetId(ctx, netSpec.IpRange, clusterScope)
	switch {
	case IsNotFound(err):
		log.V(4).Info("The net is already deleted, no net peerings expected")
		return Result{Status: ResultStatusOK}
	case err != nil:
		return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("find net: %w", err)}
	}
	svc := r.Cloud.Net(clusterScope.Tenant)
	nps, err := svc.ListNetPeerings(ctx, netId, clusterScope.GetUID())
	if err != nil {
		return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("list netPeerings: %w", err)}
	}
	for _, np := range nps {
		if np.State.Name != osc.NetPeeringStateNamePendingAcceptance && np.State.Name != osc.NetPeeringStateNameActive {
			continue
		}
		log.V(2).Info("Deleting netPeering", "netPeeringId", np.NetPeeringId)
		err = svc.DeleteNetPeering(ctx, np.NetPeeringId)
		if err != nil {
			return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("cannot delete netPeering: %w", err)}
		}
	}
	return Result{Status: ResultStatusOK}
}
