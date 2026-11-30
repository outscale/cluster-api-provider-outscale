/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package controllers

import (
	"context"
	"fmt"
	"net"
	"slices"

	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	"github.com/outscale/cluster-api-provider-outscale/cloud/scope"
	cloudnet "github.com/outscale/cluster-api-provider-outscale/cloud/services/net"
	"github.com/outscale/goutils/sdk/ptr"
	"github.com/outscale/osc-sdk-go/services/osc/v3"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

// reconcileNetPeeringRoutes reconcile the NetPeering routes.
func (r *OscClusterReconciler) reconcileNetPeeringRoutes(ctx context.Context, clusterScope *scope.ClusterScope) Result {
	log := ctrl.LoggerFrom(ctx)
	if clusterScope.GetSpec().UseExisting.Net {
		log.V(4).Info("Not reconciling netPeering routes for existing net")
		return Result{Status: ResultStatusOK}
	}
	if !clusterScope.NeedReconciliation(infrastructurev1beta2.ReconcilerNetPeeringRoutes) {
		log.V(4).Info("No need for netPeering routes reconciliation")
		return Result{Status: ResultStatusOK}
	}
	log.V(4).Info("Reconciling netPeering routes")

	netSpec := clusterScope.GetNets()[0]
	hubNetId, err := r.Tracker.getNetId(ctx, netSpec.IpRange, clusterScope)
	if err != nil {
		return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("get net: %w", err)}
	}

	svc := r.Cloud.Net(clusterScope.Tenant)
	hubIpRange := netSpec.IpRange
	hubRtbls, err := svc.GetRouteTablesFromNet(ctx, hubNetId)
	if err != nil {
		return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("list hub route tables: %w", err)}
	}

	specs, err := r.listNetPeerings(ctx, clusterScope, false)
	if err != nil {
		return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("normalize: %w", err)}
	}
	spokeRanges := lo.Map(specs, func(spec netPeeringScope, _ int) string { return spec.IPRange })
	for _, spec := range specs {
		if spec.NetID == "" {
			log.V(3).Info("Skipping netpeering without netID")
			continue
		}
		np, err := r.Tracker.getNetPeering(ctx, clusterScope, spec.NetID)
		if err != nil {
			return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("get netpeering: %w", err)}
		}

		checkRoute := func(hubSpoke string, rtbl osc.RouteTable, destRange string, svc cloudnet.Servicer) error {
			// check if route to netpeering already exists
			if slices.ContainsFunc(rtbl.Routes, func(r osc.Route) bool {
				return ptr.From(r.NetPeeringId) == np.NetPeeringId
			}) {
				return nil
			}
			// check that no route overlaps
			if r, found := lo.Find(rtbl.Routes, func(r osc.Route) bool {
				return r.DestinationIpRange != "0.0.0.0/0" && overlappingCIDR(r.DestinationIpRange, destRange)
			}); found {
				return FatalErrorf("%s overlaps an existing route to %s in %s route table %s", destRange, destination(r), hubSpoke, rtbl.RouteTableId)
			}
			// create route
			log.V(3).Info("Creating "+hubSpoke+" route to netPeering", "routeTableId", rtbl.RouteTableId, "IPRange", destRange)
			_, err := svc.CreateRoute(ctx, destRange, rtbl.RouteTableId, np.NetPeeringId, "netPeering")
			if err != nil {
				return fmt.Errorf("create %s route: %w", hubSpoke, err)
			}
			r.Recorder.Event(clusterScope.OscCluster, corev1.EventTypeNormal, infrastructurev1beta2.NetPeeringCreatedReason, "NetPeering "+hubSpoke+" route created")
			return nil
		}

		// Add all routes to spoke route table
		spokeRtbls, err := spec.spokeSvc.GetRouteTablesFromNet(ctx, spec.NetID)
		if err != nil {
			return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("list spoke route tables: %w", err)}
		}

		// filter subnet range if set
		if spec.SubnetID != "" {
			spokeRtbls = lo.Filter(spokeRtbls, func(rtbl osc.RouteTable, _ int) bool {
				return slices.ContainsFunc(rtbl.LinkRouteTables, func(l osc.LinkRouteTable) bool {
					return l.SubnetId == spec.SubnetID
				})
			})
		}
		// Add routes to spoke route tables
		for _, mgmtRtbl := range spokeRtbls {
			// Add route to hub
			if err := checkRoute("spoke", mgmtRtbl, hubIpRange, spec.spokeSvc); err != nil {
				return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("spoke to hub route: %w", err)}
			}
			// Add routes to other spokes
			for _, spokeRange := range spokeRanges {
				if spokeRange == spec.IPRange {
					continue
				}
				if err := checkRoute("spoke", mgmtRtbl, spokeRange, spec.spokeSvc); err != nil {
					return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("spoke to spoke route: %w", err)}
				}
			}
		}
		// Add routes to spoke in hub route tables
		for _, rtbl := range hubRtbls {
			if err := checkRoute("hub", rtbl, spec.IPRange, svc); err != nil {
				return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("hub to spoke route: %w", err)}
			}
		}
	}
	clusterScope.SetReconciliationGeneration(infrastructurev1beta2.ReconcilerNetPeeringRoutes)
	return Result{Status: ResultStatusOK}
}

// reconcileDeleteNetPeeringRoutes deletes routes to netpeering on the mgmt cluster. No need to delete workload routes, they will be deleted with the route tables.
func (r *OscClusterReconciler) reconcileDeleteNetPeeringRoutes(ctx context.Context, clusterScope *scope.ClusterScope) Result {
	log := ctrl.LoggerFrom(ctx)
	if clusterScope.GetSpec().UseExisting.Net {
		log.V(4).Info("Not deleting existing netPeering routes")
		return Result{Status: ResultStatusOK}
	}

	// no need to drop routes from internal route tables, they will be deleted
	specs, err := r.listNetPeerings(ctx, clusterScope, true)
	if err != nil {
		return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("normalize: %w", err)}
	}
	for _, spec := range specs {
		if spec.NetID == "" {
			log.V(3).Info("Skipping netpeering without netID")
			continue
		}

		npId, err := r.Tracker.getNetPeeringId(ctx, clusterScope, spec.NetID)
		switch {
		case IsNotFound(err):
			return Result{Status: ResultStatusOK}
		case err != nil:
			return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("get existing: %w", err)}
		}

		spokeRtbls, err := spec.spokeSvc.GetRouteTablesFromNet(ctx, spec.NetID)
		if err != nil {
			return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("list spoke route tables: %w", err)}
		}
		for _, mgmtRtbl := range spokeRtbls {
			for _, r := range mgmtRtbl.Routes {
				if ptr.From(r.NetPeeringId) != npId {
					continue
				}
				log.V(3).Info("Deleting spoke route to netPeering", "routeTableId", mgmtRtbl.RouteTableId, "IPRange", r.DestinationIpRange)
				err = spec.spokeSvc.DeleteRoute(ctx, r.DestinationIpRange, mgmtRtbl.RouteTableId)
				if err != nil {
					return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("delete mgmt route: %w", err)}
				}
			}
		}
	}
	return Result{Status: ResultStatusOK}
}

func overlappingCIDR(r1, r2 string) bool {
	if r1 == r2 {
		return true
	}
	_, c1, err1 := net.ParseCIDR(r1)
	_, c2, err2 := net.ParseCIDR(r2)
	if err1 != nil || err2 != nil {
		return false
	}
	return c2.Contains(c1.IP) || c1.Contains(c2.IP)
}

func destination(r osc.Route) string {
	switch {
	case r.DestinationServiceId != nil:
		return *r.DestinationServiceId
	case r.GatewayId != nil:
		return *r.GatewayId
	case r.NatServiceId != nil:
		return *r.NatServiceId
	case r.NetAccessPointId != nil:
		return *r.NetAccessPointId
	case r.NetPeeringId != nil:
		return *r.NetPeeringId
	case r.NicId != nil:
		return *r.NicId
	default:
		return "???"
	}
}
