/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package controllers

import (
	"context"
	"fmt"
	"slices"

	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	"github.com/outscale/cluster-api-provider-outscale/cloud/scope"
	"github.com/outscale/osc-sdk-go/services/osc/v3"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

// reconcileSecurityGroupAddRules reconciles rules for a securityGroup.
func (r *OscClusterReconciler) reconcileSecurityGroupAddRules(ctx context.Context, clusterScope *scope.ClusterScope, ruleSpecs []infrastructurev1beta2.OscSecurityGroupRule, sg *osc.SecurityGroup) error {
	log := ctrl.LoggerFrom(ctx)
	svc := r.Cloud.Compute(clusterScope.Tenant)
	for _, ruleSpec := range ruleSpecs {
		var rules []osc.SecurityGroupRule
		switch ruleSpec.Flow {
		case infrastructurev1beta2.FlowInbound:
			rules = sg.InboundRules
		case infrastructurev1beta2.FlowOutbound:
			rules = sg.OutboundRules
		}
		flow := ruleSpec.Flow
		for _, port := range ruleSpec.Ports {
			protocol, fromPort, toPort, err := port.Parse()
			if err != nil {
				log.Error(err, "Error while updating rule", "description", ruleSpec.Description)
				continue
			}
			var existingRanges []string
			for _, rule := range rules {
				if rule.FromPortRange != fromPort || rule.ToPortRange != toPort || rule.IpProtocol != protocol {
					continue
				}
				existingRanges = append(existingRanges, rule.IpRanges...)
			}
			for _, ipRange := range ruleSpec.IpRanges {
				if slices.Contains(existingRanges, ipRange) {
					continue
				}
				log.V(2).Info("Creating securityGroupRule", "flow", flow, "ipRange", ipRange, "protocol", protocol, "fromPort", fromPort, "toPort", toPort)
				_, err := svc.CreateSecurityGroupRule(ctx, sg.SecurityGroupId, string(flow), protocol, ipRange, "", fromPort, toPort)
				if err != nil {
					return fmt.Errorf("cannot create securityGroupRule: %w", err)
				}
			}
		}
	}
	return nil
}

// reconcileSecurityGroupDeleteRules deletes all rules not in spec for a securityGroup.
func (r *OscClusterReconciler) reconcileSecurityGroupDeleteRules(ctx context.Context, clusterScope *scope.ClusterScope, ruleSpecs []infrastructurev1beta2.OscSecurityGroupRule, sg *osc.SecurityGroup) error {
	log := ctrl.LoggerFrom(ctx)
	svc := r.Cloud.Compute(clusterScope.Tenant)
	checkRules := func(flow infrastructurev1beta2.Flow, rules []osc.SecurityGroupRule) error {
		for _, rule := range rules {
			// Skipping rule created by CCM. There is no way to be sure this comes from the CCM,
			// but the CCM creates rules with an associated SG, and the config from the CRD only uses ipRanges.
			if len(rule.SecurityGroupsMembers) > 0 {
				log.V(5).Info("Skipping rule associated with another SG")
				continue
			}
			var okRanges []string
			for _, ruleSpec := range ruleSpecs {
				for _, port := range ruleSpec.Ports {
					protocol, fromPort, toPort, err := port.Parse()
					if err != nil {
						log.Error(err, "Error while updating rule", "description", ruleSpec.Description)
						continue
					}
					if flow != ruleSpec.Flow ||
						rule.FromPortRange != fromPort || rule.ToPortRange != toPort ||
						rule.IpProtocol != protocol {
						continue
					}
					okRanges = append(okRanges, ruleSpec.IpRanges...)
				}
			}
			ipRanges := rule.IpRanges
			for _, ipRange := range ipRanges {
				if slices.Contains(okRanges, ipRange) {
					continue
				}
				log.V(2).Info("Deleting securityGroupRule", "flow", flow, "ipRange", ipRange, "protocol", rule.IpProtocol, "fromPort", rule.FromPortRange, "toPort", rule.ToPortRange)
				err := svc.DeleteSecurityGroupRule(ctx, sg.SecurityGroupId, string(flow), rule.IpProtocol, ipRange, "", rule.FromPortRange, rule.ToPortRange)
				if err != nil {
					return fmt.Errorf("cannot create securityGroupRule: %w", err)
				}
			}
		}
		return nil
	}
	err := checkRules(infrastructurev1beta2.FlowInbound, sg.InboundRules)
	if err != nil {
		return err
	}
	err = checkRules(infrastructurev1beta2.FlowOutbound, sg.OutboundRules)
	if err != nil {
		return err
	}
	return nil
}

// reconcileSecurityGroup reconcile the securityGroup of the cluster.
func (r *OscClusterReconciler) reconcileSecurityGroup(ctx context.Context, clusterScope *scope.ClusterScope) Result {
	log := ctrl.LoggerFrom(ctx)

	if !clusterScope.NeedReconciliation(infrastructurev1beta2.ReconcilerSecurityGroup) {
		log.V(4).Info("No need for securityGroup reconciliation")
		return Result{Status: ResultStatusOK}
	}

	if clusterScope.GetSpec().UseExisting.SecurityGroups {
		log.V(3).Info("Using existing securityGroups")
		return Result{Status: ResultStatusOK}
	}

	for _, netSpec := range clusterScope.GetNets() {
		netId, err := r.Tracker.getNetId(ctx, netSpec.IpRange, clusterScope)
		if err != nil {
			return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("get net: %w", err)}
		}
		securityGroupSvc := r.Cloud.Compute(clusterScope.Tenant)
		securityGroupsSpec := clusterScope.GetSecurityGroups()
		for _, securityGroupSpec := range securityGroupsSpec {
			securityGroup, err := r.Tracker.getSecurityGroup(ctx, netSpec.IpRange, securityGroupSpec, clusterScope)
			switch {
			case IsNotFound(err):
				log.V(3).Info("Creating securityGroup", "securityGroupName", securityGroupSpec.Name)
				name := clusterScope.GetSecurityGroupName(netSpec.IpRange, securityGroupSpec)
				securityGroup, err = securityGroupSvc.CreateSecurityGroup(ctx, netId, clusterScope.GetUID(), name, securityGroupSpec.Description, securityGroupSpec.Tag, securityGroupSpec.Roles)
				if err != nil {
					return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("cannot create securityGroup: %w", err)}
				}
				log.V(2).Info("Created securityGroup", "securityGroupId", securityGroup.SecurityGroupId)
				r.Tracker.setSecurityGroupId(clusterScope, netSpec.IpRange, securityGroupSpec, securityGroup.SecurityGroupId)
				r.Recorder.Eventf(clusterScope.OscCluster, corev1.EventTypeNormal, infrastructurev1beta2.SecurityGroupCreatedReason, "Security group created %v", securityGroupSpec.Roles)
			case err != nil:
				return Result{Status: ResultStatusUnknown, Error: fmt.Errorf("get existing: %w", err)}
			}
			ruleSpecs := securityGroupSpec.SecurityGroupRules
			if securityGroupSpec.HasRole(infrastructurev1beta2.RoleLoadBalancer) && clusterScope.HasIPRestriction() {
				ips, err := r.listNATPublicIPs(ctx, clusterScope, true)
				if err != nil {
					return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("cannot list NAT public IPs: %w", err)}
				}
				ruleSpecs = append(ruleSpecs, infrastructurev1beta2.OscSecurityGroupRule{
					Flow:     "Inbound",
					Ports:    []infrastructurev1beta2.Port{infrastructurev1beta2.APIPortStr},
					IpRanges: ips,
				})
			}
			log.V(4).Info("Checking securityGroup rules", "securityGroupId", securityGroup.SecurityGroupId)
			err = r.reconcileSecurityGroupAddRules(ctx, clusterScope, ruleSpecs, securityGroup)
			if err == nil && securityGroupSpec.Authoritative {
				err = r.reconcileSecurityGroupDeleteRules(ctx, clusterScope, ruleSpecs, securityGroup)
			}
			if err != nil {
				return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("check rules: %w", err)}
			}
		}
	}
	clusterScope.SetReconciliationGeneration(infrastructurev1beta2.ReconcilerSecurityGroup)
	return Result{Status: ResultStatusOK}
}

// reconcileDeleteSecurityGroup reconcile the deletetion of securityGroup of the cluster.
func (r *OscClusterReconciler) reconcileDeleteSecurityGroup(ctx context.Context, clusterScope *scope.ClusterScope) Result {
	log := ctrl.LoggerFrom(ctx)

	if clusterScope.GetSpec().UseExisting.SecurityGroups {
		log.V(3).Info("Not deleting existing securityGroups")
		return Result{Status: ResultStatusOK}
	}

	for _, netSpec := range clusterScope.GetNets() {
		netId, err := r.Tracker.getNetId(ctx, netSpec.IpRange, clusterScope)
		switch {
		case IsNotFound(err):
			log.V(4).Info("The net is already deleted, no securityGroup expected")
			continue
		case err != nil:
			return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("get net: %w", err)}
		}

		securityGroupSvc := r.Cloud.Compute(clusterScope.Tenant)
		securityGroups, err := securityGroupSvc.GetSecurityGroupsFromNet(ctx, netId)
		if err != nil {
			return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("list securityGroups: %w", err)}
		}
		var sgerr error
		for _, securityGroup := range securityGroups {
			if securityGroup.SecurityGroupName == "default" {
				continue
			}
			log.V(2).Info("Deleting inbound rules", "securityGroupId", securityGroup.SecurityGroupId)
			for _, rule := range securityGroup.InboundRules {
				for _, member := range rule.SecurityGroupsMembers {
					err = securityGroupSvc.DeleteSecurityGroupRule(ctx, securityGroup.SecurityGroupId, "Inbound", rule.IpProtocol, "", member.SecurityGroupId, rule.FromPortRange, rule.ToPortRange)
					if err != nil {
						return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("cannot delete rule: %w", err)}
					}
				}
			}
			log.V(2).Info("Deleting outbound rules", "securityGroupId", securityGroup.SecurityGroupId)
			for _, rule := range securityGroup.OutboundRules {
				for _, member := range rule.SecurityGroupsMembers {
					err = securityGroupSvc.DeleteSecurityGroupRule(ctx, securityGroup.SecurityGroupId, "Outbound", rule.IpProtocol, "", member.SecurityGroupId, rule.FromPortRange, rule.ToPortRange)
					if err != nil {
						return Result{Status: ResultStatusNotOK, Error: fmt.Errorf("cannot delete rule: %w", err)}
					}
				}
			}
		}
		for _, securityGroup := range securityGroups {
			if securityGroup.SecurityGroupName == "default" {
				continue
			}
			log.V(2).Info("Deleting securityGroup", "securityGroupId", securityGroup.SecurityGroupId)
			err := securityGroupSvc.DeleteSecurityGroup(ctx, securityGroup.SecurityGroupId)
			if err != nil {
				sgerr = fmt.Errorf("cannot delete %s: %w", securityGroup.SecurityGroupId, err)
			}
		}
		if sgerr != nil {
			return Result{Status: ResultStatusNotOK, Error: sgerr}
		}
	}
	return Result{Status: ResultStatusOK}
}
