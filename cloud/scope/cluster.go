/*
SPDX-FileCopyrightText: 2022 The Kubernetes Authors

SPDX-License-Identifier: Apache-2.0
*/

package scope

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"

	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	"github.com/outscale/cluster-api-provider-outscale/cloud/tenant"
	"github.com/outscale/osc-sdk-go/services/osc/v3"
	"github.com/samber/lo"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const clusterUIDLabel = "outscale.com/clusterUID"

// ClusterScopeParams is a collection of input parameters to create a new scope
type ClusterScopeParams struct {
	Client     client.Client
	Cluster    *clusterv1.Cluster
	OscCluster *infrastructurev1beta2.OscCluster
	Tenant     tenant.Tenant
}

// NewClusterScope create new clusterScope from parameters which is called at each reconciliation iteration
func NewClusterScope(params ClusterScopeParams) (*ClusterScope, error) {
	if params.Cluster == nil {
		return nil, errors.New("Cluster is required when creating a ClusterScope")
	}

	if params.OscCluster == nil {
		return nil, errors.New("OscCluster is required when creating a ClusterScope")
	}

	helper, err := patch.NewHelper(params.OscCluster, params.Client)
	if err != nil {
		return nil, fmt.Errorf("failed to init patch helper: %w", err)
	}

	return &ClusterScope{
		Client:      params.Client,
		Cluster:     params.Cluster,
		OscCluster:  params.OscCluster,
		patchHelper: helper,
		Tenant:      params.Tenant,
	}, nil
}

// ClusterScope is the basic context of the actuator that will be used
type ClusterScope struct {
	Client      client.Client
	patchHelper *patch.Helper
	Cluster     *clusterv1.Cluster
	OscCluster  *infrastructurev1beta2.OscCluster
	Tenant      tenant.Tenant
}

// Close closes the scope of the cluster configuration and status
func (s *ClusterScope) Close(ctx context.Context) error {
	return s.PatchObject(ctx)
}

// GetName return the name of the cluster
func (s *ClusterScope) GetName() string {
	return s.Cluster.GetName()
}

// GetNamespace return the namespace of the cluster
func (s *ClusterScope) GetNamespace() string {
	return s.Cluster.GetNamespace()
}

// GetUID return the uid of the cluster
func (s *ClusterScope) GetUID() string {
	explicitUID, hasExplicitUID := s.OscCluster.Labels[clusterUIDLabel]
	if hasExplicitUID {
		return explicitUID
	} else {
		return string(s.Cluster.UID)
	}
}

// EnsureExplicitUID creates the cluster UID label if missing
func (s *ClusterScope) EnsureExplicitUID() {
	_, hasExplicitUID := s.OscCluster.Labels[clusterUIDLabel]
	if !hasExplicitUID {
		s.OscCluster.Labels[clusterUIDLabel] = string(s.Cluster.UID)
	}
}

// GetAuth return outscale api context
func (s *ClusterScope) GetRegion() string {
	return s.Tenant.Region()
}

// GetSpec return the OscCluster spec
func (s *ClusterScope) GetSpec() *infrastructurev1beta2.OscClusterSpec {
	return &s.OscCluster.Spec
}

// GetNet return the net of the cluster
func (s *ClusterScope) GetNets() []infrastructurev1beta2.OscNet {
	ns := s.OscCluster.Spec.Nets
	if len(ns) == 0 {
		n := infrastructurev1beta2.DefaultNet
		ns = []infrastructurev1beta2.OscNet{n}
	}
	for i, n := range ns {
		// we work on a copy, to avoid injecting data in the source model
		if len(n.Subnets) == 0 {
			n.Subnets = s.generateSubnets(n)
			ns[i] = n
		}
	}
	return ns
}

// GetNetName return the name of the net
func (s *ClusterScope) GetNetName() string {
	return "Net for " + s.OscCluster.Name
}

// GetDefaultSubregion returns the default subregion.
func (s *ClusterScope) GetDefaultSubregion() infrastructurev1beta2.OscSubRegion {
	if len(s.GetSpec().Subregions) > 0 {
		return s.GetSpec().Subregions[0]
	}
	return ""
}

// GetSubregions returns the subregions where to deploy the cluster.
func (s *ClusterScope) GetSubregions() []infrastructurev1beta2.OscSubRegion {
	return s.GetSpec().Subregions
}

// GetSubnets returns the subnets of the cluster.
func (s *ClusterScope) generateSubnets(n infrastructurev1beta2.OscNet) []infrastructurev1beta2.OscSubnet {
	if len(n.Subnets) > 0 {
		return n.Subnets
	}
	_, net, err := net.ParseCIDR(n.IpRange)
	if err != nil {
		return nil
	}
	fds := s.GetSubregions()
	subnets := make([]infrastructurev1beta2.OscSubnet, 0, 3*len(fds))
	net.IP[2]++
	net.Mask[1], net.Mask[2] = 255, 255
	for _, fd := range fds {
		for _, roles := range [][]infrastructurev1beta2.OscRole{
			{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
			{infrastructurev1beta2.RoleWorker},
			{infrastructurev1beta2.RoleControlPlane},
		} {
			net.IP[2]++
			subnet := infrastructurev1beta2.OscSubnet{
				IpRange:   net.String(),
				Roles:     roles,
				Subregion: fd,
			}
			subnets = append(subnets, subnet)
		}
	}
	return subnets
}

var ErrNoSubnetFound = errors.New("subnet not found")

func (s *ClusterScope) GetSubnet(n infrastructurev1beta2.OscNet, role infrastructurev1beta2.OscRole, subregion infrastructurev1beta2.OscSubRegion) (infrastructurev1beta2.OscSubnet, error) {
	if subregion == "" {
		subregion = s.GetDefaultSubregion()
	}
	for _, spec := range n.Subnets {
		switch {
		case !spec.HasRole(role):
		case s.GetSubnetSubregion(spec) == subregion:
			return spec, nil
		}
	}
	return infrastructurev1beta2.OscSubnet{}, ErrNoSubnetFound
}

func (s *ClusterScope) GetSubnetsByRole(role infrastructurev1beta2.OscRole, subregion infrastructurev1beta2.OscSubRegion) ([]infrastructurev1beta2.OscSubnet, error) {
	if subregion == "" {
		subregion = s.GetDefaultSubregion()
	}
	nets := s.GetNets()
	sns := make([]infrastructurev1beta2.OscSubnet, 0, len(nets))
	for _, n := range nets {
		for _, spec := range n.Subnets {
			switch {
			case !spec.HasRole(role):
			case s.GetSubnetSubregion(spec) == subregion:
				sns = append(sns, spec)
			}
		}
	}
	if len(sns) == 0 {
		return nil, ErrNoSubnetFound
	}
	return sns, nil
}

func (s *ClusterScope) GetSingleSubnet(role infrastructurev1beta2.OscRole) (infrastructurev1beta2.OscNet, infrastructurev1beta2.OscSubnet, error) {
	for _, n := range s.GetNets() {
		for _, spec := range n.Subnets {
			if spec.HasRole(role) {
				return n, spec, nil
			}
		}
	}
	return infrastructurev1beta2.OscNet{}, infrastructurev1beta2.OscSubnet{}, ErrNoSubnetFound
}

func (s *ClusterScope) GetNetContaining(subnet infrastructurev1beta2.OscSubnet) (infrastructurev1beta2.OscNet, error) {
	for _, n := range s.GetNets() {
		if slices.ContainsFunc(n.Subnets, func(sn infrastructurev1beta2.OscSubnet) bool {
			return sn.IpRange == subnet.IpRange
		}) {
			return n, nil
		}
	}
	return infrastructurev1beta2.OscNet{}, ErrNoSubnetFound
}

func (s *ClusterScope) SubnetIsPublic(spec infrastructurev1beta2.OscSubnet) bool {
	return spec.HasRole(infrastructurev1beta2.RoleBastion) || spec.HasRole(infrastructurev1beta2.RoleLoadBalancer) || spec.HasRole(infrastructurev1beta2.RoleNat)
}

func (s *ClusterScope) GetSubnetSubregion(spec infrastructurev1beta2.OscSubnet) infrastructurev1beta2.OscSubRegion {
	if spec.Subregion != "" {
		return spec.Subregion
	}
	return s.GetDefaultSubregion()
}

func (s *ClusterScope) GetSubnetName(spec infrastructurev1beta2.OscSubnet) string {
	sr := string(s.GetSubnetSubregion(spec))
	switch {
	case s.SubnetIsPublic(spec):
		return "Public subnet for " + s.OscCluster.Name + "/" + sr
	case spec.HasRole(infrastructurev1beta2.RoleControlPlane):
		return "Controlplane subnet for " + s.OscCluster.Name + "/" + sr
	case spec.HasRole(infrastructurev1beta2.RoleWorker):
		return "Worker subnet for " + s.OscCluster.Name + "/" + sr
	default:
		return "Subnet for " + s.OscCluster.Name + "/" + sr
	}
}

// GetInternetServiceName return the name of the net
func (s *ClusterScope) GetInternetServiceName() string {
	return "Internet Service for " + s.OscCluster.Name
}

func (s *ClusterScope) GetNatServiceIPTrackingID(subnetId string) string {
	return subnetId + "/nat"
}

// GetNatServiceName return the name of a nat service
func (s *ClusterScope) GetNatServiceName(subnet infrastructurev1beta2.OscSubnet) string {
	name := "Nat service for " + s.OscCluster.Name
	if subnet.Subregion != "" {
		name += "/" + string(subnet.Subregion)
	}
	return name
}

// GetRouteTables return the routeTables of the cluster
func (s *ClusterScope) GetRouteTable(subnet infrastructurev1beta2.OscSubnet) (infrastructurev1beta2.OscRouteTable, error) {
	if len(s.OscCluster.Spec.RouteTables) > 0 {
		rt, found := lo.Find(s.OscCluster.Spec.RouteTables, func(rt infrastructurev1beta2.OscRouteTable) bool {
			return subnet.Subregion == rt.Subregion && subnet.HasRole(rt.Role)
		})
		if !found {
			return infrastructurev1beta2.OscRouteTable{}, errors.New("no route table found in spec")
		}
		return rt, nil
	}
	rtbl := infrastructurev1beta2.OscRouteTable{
		Subregion: s.GetSubnetSubregion(subnet),
	}
	switch {
	case s.GetSpec().Disable.Internet:
	case s.SubnetIsPublic(subnet):
		rtbl.Routes = []infrastructurev1beta2.OscRoute{{Destination: "0.0.0.0/0", TargetType: "gateway"}}
	default:
		rtbl.Routes = []infrastructurev1beta2.OscRoute{{Destination: "0.0.0.0/0", TargetType: "nat"}}
	}
	return rtbl, nil
}

// HasIPRestriction returns true if AllowFromIps is set.
func (s *ClusterScope) HasIPRestriction() bool {
	return len(s.OscCluster.Spec.AllowFromIPRanges) > 0
}

func (s *ClusterScope) getAdditionalRules(roles ...infrastructurev1beta2.OscRole) []infrastructurev1beta2.OscSecurityGroupRule {
	for _, ar := range s.GetSpec().AdditionalSecurityRules {
		if slices.Equal(roles, ar.Roles) {
			return ar.Rules
		}
	}
	return nil
}

func (s *ClusterScope) HasNetPeering() bool {
	return len(s.GetSpec().NetPeerings) > 0 || len(s.GetSpec().Nets) > 1
}

// GetSecurityGroups returns the list of all security groups for the cluster.
func (s *ClusterScope) GetSecurityGroups() []infrastructurev1beta2.OscSecurityGroup {
	if len(s.OscCluster.Spec.SecurityGroups) > 0 {
		return s.getManualSecurityGroups()
	}
	return s.getAutomaticSecurityGroups()
}

func (s *ClusterScope) getManualSecurityGroups() []infrastructurev1beta2.OscSecurityGroup {
	allowedIn := s.OscCluster.Spec.AllowFromIPRanges
	allowedOut := s.OscCluster.Spec.AllowToIPRanges
	if len(allowedIn) == 0 && len(allowedOut) == 0 {
		return s.OscCluster.Spec.SecurityGroups
	}
	sgs := slices.Clone(s.OscCluster.Spec.SecurityGroups)
	for i := range sgs {
		sgs[i].SecurityGroupRules = slices.Clone(sgs[i].SecurityGroupRules)
	}
	if len(allowedIn) > 0 {
		for i := range sgs {
			if sgs[i].HasRole(infrastructurev1beta2.RoleLoadBalancer) {
				sgs[i].SecurityGroupRules = append(
					sgs[i].SecurityGroupRules,
					infrastructurev1beta2.OscSecurityGroupRule{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/6443"}, IpRanges: allowedIn},
				)
			}
			if sgs[i].HasRole(infrastructurev1beta2.RoleBastion) {
				sgs[i].SecurityGroupRules = append(
					sgs[i].SecurityGroupRules,
					infrastructurev1beta2.OscSecurityGroupRule{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/22"}, IpRanges: allowedIn},
				)
			}
		}
	}
	if len(allowedOut) > 0 {
		for i := range sgs {
			if (sgs[i].HasRole(infrastructurev1beta2.RoleWorker) &&
				sgs[i].HasRole(infrastructurev1beta2.RoleControlPlane)) ||
				sgs[i].HasRole(infrastructurev1beta2.RoleBastion) {
				sgs[i].SecurityGroupRules = append(
					sgs[i].SecurityGroupRules,
					infrastructurev1beta2.OscSecurityGroupRule{Flow: infrastructurev1beta2.FlowOutbound, Ports: []infrastructurev1beta2.Port{"-1"}, IpRanges: allowedOut},
				)
			}
		}
	}
	return sgs
}

func (s *ClusterScope) getAutomaticSecurityGroups() []infrastructurev1beta2.OscSecurityGroup {
	var allSN, allSNCP, allSNBastion []string
	nets := s.GetNets()
	allN := make([]string, 0, len(nets))
	for _, n := range nets {
		allN = append(allN, n.IpRange)
		for _, sn := range n.Subnets {
			if sn.HasRole(infrastructurev1beta2.RoleBastion) {
				allSNBastion = append(allSNBastion, sn.IpRange)
			}
			if s.SubnetIsPublic(sn) {
				continue
			}
			if sn.HasRole(infrastructurev1beta2.RoleControlPlane) {
				allSNCP = append(allSNCP, sn.IpRange)
			}
			allSN = append(allSN, sn.IpRange)
		}
	}
	allowedIn := s.OscCluster.Spec.AllowFromIPRanges
	if len(allowedIn) == 0 {
		allowedIn = []string{"0.0.0.0/0"}
	}
	lb := infrastructurev1beta2.OscSecurityGroup{
		Name:        s.GetName() + "-lb",
		Description: "LB securityGroup for " + s.GetName(),
		Roles:       []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer},
		SecurityGroupRules: []infrastructurev1beta2.OscSecurityGroupRule{
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/6443"}, IpRanges: allowedIn},
			{Flow: infrastructurev1beta2.FlowOutbound, Ports: []infrastructurev1beta2.Port{"tcp/6443"}, IpRanges: allSNCP},
		},
		Authoritative: true,
	}
	lb.SecurityGroupRules = append(lb.SecurityGroupRules, s.getAdditionalRules(infrastructurev1beta2.RoleLoadBalancer)...)

	worker := infrastructurev1beta2.OscSecurityGroup{
		Name:        s.GetName() + "-worker",
		Description: "Worker securityGroup for " + s.GetName(),
		Roles:       []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
		SecurityGroupRules: []infrastructurev1beta2.OscSecurityGroupRule{
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/443", "tcp/1024-65535"}, IpRanges: allSNCP},
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/10250 # Kubelet"}, IpRanges: allSN},
		},
		Authoritative: true,
	}
	worker.SecurityGroupRules = append(worker.SecurityGroupRules, s.getAdditionalRules(infrastructurev1beta2.RoleWorker)...)

	controlplane := infrastructurev1beta2.OscSecurityGroup{
		Name:        s.GetName() + "-controlplane",
		Description: "Controlplane securityGroup for " + s.GetName(),
		Roles:       []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
		SecurityGroupRules: []infrastructurev1beta2.OscSecurityGroupRule{
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/6443"}, IpRanges: allN}, // API
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/2378-2380 # etcd", "tcp/10250-10252 # Kubelet"}, IpRanges: allSNCP},
		},
		Authoritative: true,
	}
	controlplane.SecurityGroupRules = append(controlplane.SecurityGroupRules, s.getAdditionalRules(infrastructurev1beta2.RoleControlPlane)...)

	allowedOut := s.OscCluster.Spec.AllowToIPRanges
	switch {
	case len(allowedOut) == 0:
		allowedOut = []string{"0.0.0.0/0"}
	case allowedOut[0] == "":
		allowedOut = nil
	}

	node := infrastructurev1beta2.OscSecurityGroup{
		Name:        s.GetName() + "-node",
		Description: "Node securityGroup for " + s.GetName(),
		Roles:       []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker},
		SecurityGroupRules: []infrastructurev1beta2.OscSecurityGroupRule{
			// Calico - see https://docs.tigera.io/calico/latest/getting-started/kubernetes/requirements#network-requirements
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{
				"tcp/179 # Calico (BGP)",
				"udp/4789 # Calico (VXLAN/flannel)",
				"udp/5473 # Calico (Typha)",
				"udp/8285 # Calico (Flannel)",
				"udp/51820-51821 # Calico (Wiregard)",
				"4 # Calico (IP-in-IP)",
			}, IpRanges: allN},

			// Cillium - see https://docs.cilium.io/en/stable/operations/system_requirements/#firewall-rules
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{
				"icmp/8 # Cillium (ICMP)",
				"tcp/4240 # Cillium (Health)",
				"tcp/4244 # Cillium (Hubble)",
				"udp/8472 # Cillium (VXLAN)",
				"udp/51871 # Cillium (Wiregard)",
			}, IpRanges: allN},

			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/30000-32767"}, IpRanges: allN}, // NodePort
			{Flow: infrastructurev1beta2.FlowOutbound, Ports: []infrastructurev1beta2.Port{"-1"}, IpRanges: allN},             // internal traffic
		},
		Tag:           "OscK8sMainSG",
		Authoritative: true,
	}
	// Outbound traffic
	if len(allowedOut) > 0 {
		node.SecurityGroupRules = append(
			node.SecurityGroupRules,
			infrastructurev1beta2.OscSecurityGroupRule{Flow: infrastructurev1beta2.FlowOutbound, Ports: []infrastructurev1beta2.Port{"-1"}, IpRanges: allowedOut},
		)
	}
	node.SecurityGroupRules = append(node.SecurityGroupRules, s.getAdditionalRules(infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker)...)

	if !s.OscCluster.Spec.Bastion.Enable {
		return []infrastructurev1beta2.OscSecurityGroup{lb, worker, controlplane, node}
	}
	node.SecurityGroupRules = append(node.SecurityGroupRules, infrastructurev1beta2.OscSecurityGroupRule{
		Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/22"}, IpRanges: allSNBastion,
	})
	bastion := infrastructurev1beta2.OscSecurityGroup{
		Name:        s.GetName() + "-bastion",
		Description: "Bastion securityGroup for " + s.GetName(),
		Roles:       []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleBastion},
		SecurityGroupRules: []infrastructurev1beta2.OscSecurityGroupRule{
			{Flow: infrastructurev1beta2.FlowInbound, Ports: []infrastructurev1beta2.Port{"tcp/22"}, IpRanges: allowedIn},
			{Flow: infrastructurev1beta2.FlowOutbound, Ports: []infrastructurev1beta2.Port{"tcp/22"}, IpRanges: allN},
		},
		Authoritative: true,
	}
	// Outbound traffic
	if len(allowedOut) > 0 {
		bastion.SecurityGroupRules = append(
			bastion.SecurityGroupRules,
			infrastructurev1beta2.OscSecurityGroupRule{Flow: infrastructurev1beta2.FlowOutbound, Ports: []infrastructurev1beta2.Port{"-1"}, IpRanges: allowedOut},
		)
	}
	bastion.SecurityGroupRules = append(bastion.SecurityGroupRules, s.getAdditionalRules(infrastructurev1beta2.RoleBastion)...)

	return []infrastructurev1beta2.OscSecurityGroup{lb, worker, controlplane, node, bastion}
}

var ErrNoSecurityGroupFound = errors.New("no security group found")

// getSecurityGroupsForNames returns the security group having names.
func (s *ClusterScope) getSecurityGroupsForNames(names []infrastructurev1beta2.OscSecurityGroupElement) ([]infrastructurev1beta2.OscSecurityGroup, error) {
	var sgs []infrastructurev1beta2.OscSecurityGroup
LOOPNAMES:
	for _, name := range names {
		for _, spec := range s.GetSecurityGroups() {
			if spec.Name == name.Name {
				sgs = append(sgs, spec)
				continue LOOPNAMES
			}
		}
		return nil, ErrNoSecurityGroupFound
	}
	return sgs, nil
}

// GetSecurityGroupsFor returns the security groups having names or a role.
func (s *ClusterScope) GetSecurityGroupsFor(names []infrastructurev1beta2.OscSecurityGroupElement, role infrastructurev1beta2.OscRole) ([]infrastructurev1beta2.OscSecurityGroup, error) {
	if len(names) > 0 {
		return s.getSecurityGroupsForNames(names)
	}
	var sgs []infrastructurev1beta2.OscSecurityGroup
	for _, spec := range s.GetSecurityGroups() {
		if spec.HasRole(role) {
			sgs = append(sgs, spec)
		}
	}
	return sgs, nil
}

// GetSecurityGroupName returns the SecurityGroupName attribute value for a security group.
func (s *ClusterScope) GetSecurityGroupName(ipRange string, sg infrastructurev1beta2.OscSecurityGroup) string {
	var (
		prefix  string
		noRoles bool
	)
	_, idx, found := lo.FindIndexOf(s.GetSpec().Nets, func(n infrastructurev1beta2.OscNet) bool {
		return n.IpRange == ipRange
	})
	switch {
	case found && idx > 0:
		prefix = ipRange
	case sg.Name != "":
		prefix = sg.Name
		noRoles = true
	default:
		prefix = s.GetName()
	}

	var name strings.Builder
	name.WriteString(prefix)
	name.WriteString("-")
	if !noRoles {
		for _, role := range sg.Roles {
			name.WriteString(string(role))
			name.WriteString("-")
		}
	}
	name.WriteString(s.GetUID())
	return name.String()
}

// SetFailureDomain sets the infrastructure provider failure domain key to the spec given as input.
func (s *ClusterScope) SetFailureDomain(id string, spec clusterv1.FailureDomainSpec) {
	if s.OscCluster.Status.FailureDomains == nil {
		s.OscCluster.Status.FailureDomains = make(clusterv1.FailureDomains)
	}
	s.OscCluster.Status.FailureDomains[id] = spec
}

// GetLoadBalancer return the loadbalanacer of the cluster
func (s *ClusterScope) GetLoadBalancer() infrastructurev1beta2.OscLoadBalancer {
	lb := s.OscCluster.Spec.LoadBalancer
	if lb.Name == "" {
		lb.Name = s.GetName() + "-k8s"
	}
	lb.SetDefaultValue()
	return lb
}

// GetSecurityGroupRule return slices of securityGroupRule asscociated with securityGroup Name
func (s *ClusterScope) GetSecurityGroupRule(name string) []infrastructurev1beta2.OscSecurityGroupRule {
	securityGroups := s.OscCluster.Spec.SecurityGroups
	for _, securityGroup := range securityGroups {
		if securityGroup.Name == name {
			return securityGroup.SecurityGroupRules
		}
	}
	return nil
}

func (s *ClusterScope) GetKeypair() *infrastructurev1beta2.OscKeypair {
	skp := s.GetSpec().Keypair
	if skp == nil || skp.SecretName != "" {
		return skp
	}
	kp := *skp
	kp.SecretName = s.OscCluster.Name + "-keypair"
	return &kp
}

// SetControlPlaneEndpoint set controlPlane endpoint
func (s *ClusterScope) SetControlPlaneEndpoint(apiEndpoint clusterv1.APIEndpoint) {
	s.OscCluster.Spec.ControlPlaneEndpoint = apiEndpoint
}

// GetControlPlaneEndpoint get controlPlane endpoint
func (s *ClusterScope) GetControlPlaneEndpoint() clusterv1.APIEndpoint {
	return s.OscCluster.Spec.ControlPlaneEndpoint
}

// GetControlPlaneEndpointHost get controlPlane endpoint host
func (s *ClusterScope) GetControlPlaneEndpointHost() string {
	return s.OscCluster.Spec.ControlPlaneEndpoint.Host
}

// GetControlPlaneEndpointPort get controlPlane endpoint port
func (s *ClusterScope) GetControlPlaneEndpointPort() int32 {
	return s.OscCluster.Spec.ControlPlaneEndpoint.Port
}

// SetReady set the ready status of the cluster
func (s *ClusterScope) SetReady() {
	s.OscCluster.Status.Ready = true
}

// IsReady checks if a cluster was reported as ready
func (m *ClusterScope) IsReady() bool {
	return m.OscCluster.Status.Ready && conditions.IsTrue(m.OscCluster, clusterv1.ReadyCondition)
}

// GetBastion return the vm bastion
func (s *ClusterScope) GetBastion() infrastructurev1beta2.OscBastion {
	if !s.OscCluster.Spec.Bastion.Enable {
		return infrastructurev1beta2.OscBastion{}
	}
	bastionSpec := s.OscCluster.Spec.Bastion
	bastionSpec.SetDefaultValue()
	return bastionSpec
}

// GetBastionName return the name of the bastion
func (s *ClusterScope) GetBastionName() string {
	if s.OscCluster.Spec.Bastion.Name != "" {
		return s.OscCluster.Spec.Bastion.Name
	}
	return "Bastion for " + s.GetName()
}

func (s *ClusterScope) GetBastionClientToken() string {
	if s.OscCluster.Spec.Bastion.Name != "" {
		ct := s.OscCluster.Spec.Bastion.Name + "-" + s.GetUID()
		if len(ct) > 64 {
			ct = ct[len(ct)-64:]
		}
		return ct
	}
	return "bastion-" + s.GetUID()
}

// GetBastionPrivateIps return the bastion privateIps
func (s *ClusterScope) GetBastionPrivateIps() []infrastructurev1beta2.OscPrivateIpElement {
	return s.GetBastion().PrivateIps
}

// GetBastionSecurityGroups return the bastion securityGroups
func (s *ClusterScope) GetBastionSecurityGroups() []infrastructurev1beta2.OscSecurityGroupElement {
	return s.GetBastion().SecurityGroupNames
}

// SetVmState set vmstate
func (s *ClusterScope) SetVmState(v osc.VmState) {
	s.OscCluster.Status.VmState = &v
}

// SetVmState set vmstate
func (s *ClusterScope) GetVmState() *osc.VmState {
	return s.OscCluster.Status.VmState
}

// GetResources returns the resource list from the OscCluster status.
func (s *ClusterScope) GetResources() *infrastructurev1beta2.OscClusterResources {
	return &s.OscCluster.Status.Resources
}

func (s *ClusterScope) getreconciliationRule(reconciler infrastructurev1beta2.Reconciler) infrastructurev1beta2.OscReconciliationRule {
	for _, r := range s.GetSpec().ReconciliationRules {
		if slices.Contains(r.AppliesTo, infrastructurev1beta2.ReconcilerAll) || slices.Contains(r.AppliesTo, reconciler) {
			return r
		}
	}
	switch reconciler {
	case infrastructurev1beta2.ReconcilerSecurityGroup:
		return infrastructurev1beta2.OscReconciliationRule{
			Mode:                 infrastructurev1beta2.ReconciliationModeRandom,
			ReconciliationChance: 10,
		}
	default:
		return infrastructurev1beta2.OscReconciliationRule{
			Mode: infrastructurev1beta2.ReconciliationModeOnChange,
		}
	}
}

var Rand = func() int {
	return rand.IntN(100)
}

// NeedReconciliation returns true if a reconciler needs to run.
func (s *ClusterScope) NeedReconciliation(reconciler infrastructurev1beta2.Reconciler) bool {
	if s.OscCluster.Status.ReconcilerGeneration == nil {
		return true
	}
	if s.OscCluster.Status.ReconcilerGeneration[reconciler] < s.OscCluster.Generation {
		return true
	}
	r := s.getreconciliationRule(reconciler)
	switch r.Mode {
	case infrastructurev1beta2.ReconciliationModeAlways:
		return true
	case infrastructurev1beta2.ReconciliationModeRandom:
		return Rand() < r.ReconciliationChance
	default:
		return false
	}
}

// SetReconciliationGeneration marks a reconciler as having finished its job for a specific cluster generation.
func (s *ClusterScope) SetReconciliationGeneration(reconciler infrastructurev1beta2.Reconciler) {
	if s.OscCluster.Status.ReconcilerGeneration == nil {
		s.OscCluster.Status.ReconcilerGeneration = map[infrastructurev1beta2.Reconciler]int64{}
	}
	s.OscCluster.Status.ReconcilerGeneration[reconciler] = s.OscCluster.Generation
}

// PatchObject keep the cluster configuration and status
func (s *ClusterScope) PatchObject(ctx context.Context) error {
	// TODO: check for missing conditions
	setConditions := []clusterv1.ConditionType{
		infrastructurev1beta2.NetReadyCondition,
		infrastructurev1beta2.SubnetsReadyCondition,
		infrastructurev1beta2.InternetServicesReadyCondition,
		infrastructurev1beta2.NatServicesReadyCondition,
		infrastructurev1beta2.RouteTablesReadyCondition,
		infrastructurev1beta2.SecurityGroupReadyCondition,
		infrastructurev1beta2.NetAccessPointsReadyCondition,
		infrastructurev1beta2.NetPeeringReadyCondition,
		infrastructurev1beta2.LoadBalancerReadyCondition,
	}
	conditions.SetSummary(
		s.OscCluster,
		conditions.WithConditions(setConditions...),
		conditions.WithStepCounterIf(s.OscCluster.ObjectMeta.DeletionTimestamp.IsZero()),
		conditions.WithStepCounter(),
	)
	return s.patchHelper.Patch(
		ctx,
		s.OscCluster,
		patch.WithOwnedConditions{Conditions: []clusterv1.ConditionType{
			clusterv1.ReadyCondition,
			infrastructurev1beta2.NetReadyCondition,
			infrastructurev1beta2.SubnetsReadyCondition,
			infrastructurev1beta2.InternetServicesReadyCondition,
			infrastructurev1beta2.NatServicesReadyCondition,
			infrastructurev1beta2.LoadBalancerReadyCondition,
		}},
	)
}

func (s *ClusterScope) ListMachines(ctx context.Context) ([]*clusterv1.Machine, []*infrastructurev1beta2.OscMachine, error) {
	var machineListRaw clusterv1.MachineList
	machineByOscMachineName := make(map[string]*clusterv1.Machine)
	if err := s.Client.List(ctx, &machineListRaw, client.InNamespace(s.GetNamespace())); err != nil {
		return nil, nil, err
	}
	expectedGk := infrastructurev1beta2.GroupVersion.WithKind("OscMachine").GroupKind()
	for pos := range machineListRaw.Items {
		m := &machineListRaw.Items[pos]
		actualGk := m.Spec.InfrastructureRef.GroupVersionKind().GroupKind()
		if m.Spec.ClusterName != s.Cluster.Name || actualGk.String() != expectedGk.String() {
			continue
		}
		machineByOscMachineName[m.Spec.InfrastructureRef.Name] = m
	}
	var oscMachineListRaw infrastructurev1beta2.OscMachineList
	if err := s.Client.List(ctx, &oscMachineListRaw, client.InNamespace(s.GetNamespace())); err != nil {
		return nil, nil, err
	}
	machineList := make([]*clusterv1.Machine, 0, len(oscMachineListRaw.Items))

	oscMachineList := make([]*infrastructurev1beta2.OscMachine, 0, len(oscMachineListRaw.Items))
	for pos := range oscMachineListRaw.Items {
		oscm := &oscMachineListRaw.Items[pos]
		m, ok := machineByOscMachineName[oscm.Name]
		if !ok {
			continue
		}
		machineList = append(machineList, m)
		oscMachineList = append(oscMachineList, oscm)
	}
	return machineList, oscMachineList, nil
}
