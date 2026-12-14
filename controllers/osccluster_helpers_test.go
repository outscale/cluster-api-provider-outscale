/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package controllers_test

import (
	"errors"
	"testing"

	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	tag "github.com/outscale/cluster-api-provider-outscale/cloud/services/tag"
	"github.com/outscale/cluster-api-provider-outscale/controllers"
	"github.com/outscale/osc-sdk-go/services/osc/v3"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func patchMoveCluster() patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Status = infrastructurev1beta2.OscClusterStatus{}
	}
}

func patchDeleteCluster() patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.DeletionTimestamp = new(metav1.Now())
		if len(m.Finalizers) == 0 {
			m.Finalizers = []string{controllers.OscClusterFinalizer}
		}
	}
}

func patchUseExistingNet() patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.UseExisting.Net = true
		// NAT public IP was not allocated by us, it is not tracked
		m.Status.Resources.PublicIPs = nil
	}
}

func patchUseExistingSecurityGroups() patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.UseExisting.SecurityGroups = true
	}
}

func patchRestrictFromIP(ips ...string) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.AllowFromIPRanges = ips
	}
}

func patchRestrictToIP(ips ...string) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.AllowToIPRanges = ips
	}
}

func patchManualSGs(sgs []infrastructurev1beta2.OscSecurityGroup) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Generation++
		m.Spec.SecurityGroups = sgs
	}
}

func patchAddSGRule(name string, r infrastructurev1beta2.OscSecurityGroupRule) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Generation++
		for i, sg := range m.Spec.SecurityGroups {
			if sg.Name == name {
				m.Spec.SecurityGroups[i].SecurityGroupRules = append(m.Spec.SecurityGroups[i].SecurityGroupRules, r)
				return
			}
		}
	}
}

func patchAdditionalSGRule(add infrastructurev1beta2.OscAdditionalSecurityRules) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Generation++
		m.Spec.AdditionalSecurityRules = append(m.Spec.AdditionalSecurityRules, add)
	}
}

func patchIncrementClusterGeneration() patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Generation++
	}
}

func patchSubregions(subregions ...infrastructurev1beta2.OscSubRegion) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.Subregions = subregions
	}
}

func patchNATIPFromPool(name string) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.NatPublicIpPool = name
	}
}

func patchUseCredentials(c infrastructurev1beta2.OscCredentials) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.Credentials = &c
	}
}

func patchDisableLB() patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.Disable.Loadbalancer = true
		m.Spec.LoadBalancer = infrastructurev1beta2.OscLoadBalancer{}
		m.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{
			Host: "api.example.com",
			Port: 443,
		}
	}
}

func patchCreateKeypair(kp infrastructurev1beta2.OscKeypair) patchOSCClusterFunc {
	return func(m *infrastructurev1beta2.OscCluster) {
		m.Spec.Keypair = &kp
	}
}

func mockGetAccountID(id, ak string) mockFunc {
	return func(s *MockCloudServices) {
		s.AccountMock.EXPECT().
			GetAccountID(gomockContextHasTenant(ak)).
			Return(id, nil)
	}
}

func mockNetFound(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetNet(gomock.Any(), gomock.Eq(id)).
			Return(&osc.Net{NetId: id}, nil)
	}
}

func mockGetNet(id string, net *osc.Net) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetNet(gomock.Any(), gomock.Eq(id)).
			Return(net, nil)
	}
}

func mockListNets(cluster string, nets []osc.Net) mockFunc {
	if nets == nil {
		return func(s *MockCloudServices) {
			s.NetMock.EXPECT().
				ListNets(gomock.Any(), gomock.Eq(cluster)).
				Return(nets, nil).MinTimes(1)
		}
	}
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			ListNets(gomock.Any(), gomock.Eq(cluster)).
			Return(nets, nil)
	}
}

func mockCreateNet(ipRange, clusterID, netName, netId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateNet(gomock.Any(), gomock.Eq(ipRange), gomock.Eq(clusterID), gomock.Eq(netName)).
			Return(&osc.Net{NetId: netId}, nil)
	}
}

func mockCantCreateNet() mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateNet(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, errors.New("can't create"))
	}
}

func mockDeleteNet(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			DeleteNet(gomock.Any(), gomock.Eq(id)).
			Return(nil)
	}
}

func mockGetSubnetFromNet(netId, ipRange string, sn *osc.Subnet) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetSubnetFromNet(gomock.Any(), gomock.Eq(netId), gomock.Eq(ipRange)).
			Return(sn, nil)
	}
}

func mockGetSubnet(id string, subnet *osc.Subnet) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetSubnet(gomock.Any(), gomock.Eq(id)).
			Return(subnet, nil)
	}
}

func mockSubnetFound(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetSubnet(gomock.Any(), gomock.Eq(id)).
			Return(&osc.Subnet{SubnetId: id}, nil)
	}
}

func mockCreateSubnet(spec infrastructurev1beta2.OscSubnet, netId, clusterID, name, subnetId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateSubnet(gomock.Any(), gomock.Eq(spec), gomock.Eq(netId), gomock.Eq(clusterID), gomock.Eq(name)).
			Return(&osc.Subnet{SubnetId: subnetId, NetId: netId, IpRange: spec.IpRange}, nil)
	}
}

func mockDeleteSubnet(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			DeleteSubnet(gomock.Any(), gomock.Eq(id)).
			Return(nil)
	}
}

func mockInternetServiceFound(netId, id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetInternetService(gomock.Any(), gomock.Eq(id)).
			Return(&osc.InternetService{
				InternetServiceId: id,
				NetId:             netId,
			}, nil)
	}
}

func mockInternetServiceForNetFound(netId, id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetInternetServiceForNet(gomock.Any(), gomock.Eq(netId)).
			Return(&osc.InternetService{
				InternetServiceId: id,
				NetId:             netId,
			}, nil)
	}
}

func mockGetInternetServiceForNet(netId string, is *osc.InternetService) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetInternetServiceForNet(gomock.Any(), gomock.Eq(netId)).
			Return(is, nil)
	}
}

func mockCreateInternetService(name, clusterId, internetServiceId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateInternetService(gomock.Any(), gomock.Eq(name), gomock.Eq(clusterId)).
			Return(&osc.InternetService{
				InternetServiceId: internetServiceId,
			}, nil)
	}
}

func mockLinkInternetService(id, netId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			LinkInternetService(gomock.Any(), gomock.Eq(id), gomock.Eq(netId)).
			Return(nil)
	}
}

func mockUnlinkInternetService(id, netId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			UnlinkInternetService(gomock.Any(), gomock.Eq(id), gomock.Eq(netId)).
			Return(nil)
	}
}

func mockDeleteInternetService(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			DeleteInternetService(gomock.Any(), gomock.Eq(id)).
			Return(nil)
	}
}

func mockGetSecurityGroupFromName(name string, sg *osc.SecurityGroup) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().
			GetSecurityGroupFromName(gomock.Any(), gomock.Eq(name)).
			Return(sg, nil)
	}
}

func mockGetSecurityGroup(sgId string, sg *osc.SecurityGroup) mockFunc {
	return func(s *MockCloudServices) {
		sg.SecurityGroupId = sgId
		s.ComputeMock.EXPECT().
			GetSecurityGroup(gomock.Any(), gomock.Eq(sgId)).
			Return(sg, nil)
	}
}

func mockCreateSecurityGroup(netId, clusterId, name, description, tag string, roles []infrastructurev1beta2.OscRole, sgId string) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().
			CreateSecurityGroup(gomock.Any(), gomock.Eq(netId), gomock.Eq(clusterId), gomock.Eq(name), gomock.Eq(description), gomock.Eq(tag), gomock.Eq(roles)).
			Return(&osc.SecurityGroup{SecurityGroupId: sgId}, nil)
	}
}

func mockCreateSecurityGroupRule(sg, flow, proto, ipRanges string, fromPort, toPort int) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().
			CreateSecurityGroupRule(gomock.Any(), sg, flow, proto, ipRanges, "", fromPort, toPort).
			Return(&osc.SecurityGroup{SecurityGroupId: sg}, nil)
	}
}

func mockDeleteSecurityGroupRule(sg, flow, proto, ipRange, sgMember string, fromPort, toPort int) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().
			DeleteSecurityGroupRule(gomock.Any(), gomock.Eq(sg), gomock.Eq(flow), gomock.Eq(proto), gomock.Eq(ipRange), gomock.Eq(sgMember), gomock.Eq(fromPort), gomock.Eq(toPort)).
			Return(nil)
	}
}

func mockDeleteSecurityGroup(sg string, err error) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().
			DeleteSecurityGroup(gomock.Any(), gomock.Eq(sg)).
			Return(err)
	}
}

func mockGetRouteTablesFromNet(netId string, rts []osc.RouteTable) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetRouteTablesFromNet(gomock.Any(), gomock.Eq(netId)).
			Return(rts, nil)
	}
}

func mockCreateRouteTable(netId, clusterID, name, routeTableId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateRouteTable(gomock.Any(), gomock.Eq(netId), gomock.Eq(clusterID), gomock.Eq(name)).
			Return(&osc.RouteTable{RouteTableId: routeTableId}, nil)
	}
}

func mockLinkRouteTable(routeTableId, subnetId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			LinkRouteTable(gomock.Any(), gomock.Eq(routeTableId), gomock.Eq(subnetId)).
			Return("", nil)
	}
}

func mockCreateRoute(routeTableId, dest, resourceId, resourceType string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateRoute(gomock.Any(), gomock.Eq(dest), gomock.Eq(routeTableId), gomock.Eq(resourceId), gomock.Eq(resourceType)).
			Return(&osc.RouteTable{}, nil)
	}
}

func mockUnlinkRouteTable(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			UnlinkRouteTable(gomock.Any(), gomock.Eq(id)).
			Return(nil)
	}
}

func mockDeleteRouteTable(routeTableId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			DeleteRouteTable(gomock.Any(), gomock.Eq(routeTableId)).
			Return(nil)
	}
}

func mockListNatServices(netId string, nats []osc.NatService) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			ListNatServices(gomock.Any(), gomock.Eq(netId)).
			Return(nats, nil)
	}
}

func mockGetNatServiceFromSubnet(subnetId string, ns *osc.NatService) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetNatServiceForSubnet(gomock.Any(), gomock.Eq(subnetId)).
			Return(ns, nil)
	}
}

func mockNatServiceNotFound(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetNatService(gomock.Any(), gomock.Eq(id)).
			Return(nil, nil)
	}
}

func mockNatServiceFound(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetNatService(gomock.Any(), gomock.Eq(id)).
			Return(&osc.NatService{
				NatServiceId: id,
			}, nil)
	}
}

func mockCreateNatService(publicIpId, subnetId, name, clusterID, natServiceId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateNatService(gomock.Any(), gomock.Eq(publicIpId), gomock.Eq(subnetId), gomock.Eq(name), gomock.Eq(clusterID)).
			Return(&osc.NatService{NatServiceId: natServiceId}, nil)
	}
}

func mockDeleteNatService(id string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			DeleteNatService(gomock.Any(), gomock.Eq(id)).
			Return(nil)
	}
}

func mockGetLoadBalancer(name string, lb *osc.LoadBalancer) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetLoadBalancer(gomock.Any(), gomock.Eq(name)).
			Return(lb, nil)
	}
}

func mockListNetAccessPoints(netId string, naps []osc.NetAccessPoint) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			ListNetAccessPoints(gomock.Any(), gomock.Eq(netId)).
			Return(naps, nil)
	}
}

func mockLoadBalancerFound(name, nameTag string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			GetLoadBalancer(gomock.Any(), gomock.Eq(name)).
			Return(&osc.LoadBalancer{
				LoadBalancerName: name,
				DnsName:          name + ".lbu.outscale.com",
				Tags:             []osc.ResourceTag{{Key: tag.NameKey, Value: nameTag}},
				HealthCheck:      osc.HealthCheck{},
			}, nil)
	}
}

func mockCreateLoadBalancer(loadBalancerName string, loadBalancerType infrastructurev1beta2.OscLoadBalancerType, subnetId, securityGroupId string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateLoadBalancer(gomock.Any(), gomock.Cond(func(spec *infrastructurev1beta2.OscLoadBalancer) bool {
				return spec.Name == loadBalancerName && spec.Type == loadBalancerType
			}), gomock.Eq(subnetId), gomock.Eq(securityGroupId)).
			Return(&osc.LoadBalancer{
				LoadBalancerName: loadBalancerName,
				DnsName:          loadBalancerName + ".outscale.dev",
				Listeners:        []osc.Listener{{LoadBalancerPort: 6443}},
			}, nil)
	}
}

func mockConfigureHealthCheck(loadBalancerName string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			ConfigureHealthCheck(gomock.Any(), gomock.Cond(func(spec *infrastructurev1beta2.OscLoadBalancer) bool {
				return spec.Name == loadBalancerName
			})).
			Return(&osc.LoadBalancer{
				LoadBalancerName: loadBalancerName,
				DnsName:          loadBalancerName + ".outscale.dev",
				Listeners:        []osc.Listener{{LoadBalancerPort: 6443}},
			}, nil)
	}
}

func mockCreateLoadBalancerTag(loadBalancerName, nameTag string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			CreateLoadBalancerTag(gomock.Any(), gomock.Cond(func(spec *infrastructurev1beta2.OscLoadBalancer) bool {
				return spec.Name == loadBalancerName
			}), gomock.Eq(&osc.ResourceTag{Key: tag.NameKey, Value: nameTag})).
			Return(nil)
	}
}

func mockDeleteLoadBalancer(name string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().
			DeleteLoadBalancer(gomock.Any(), gomock.Cond(func(spec *infrastructurev1beta2.OscLoadBalancer) bool {
				return spec.Name == name
			})).
			Return(nil)
	}
}

func mockReadOwnedByTag(rsrcType tag.ResourceType, clusterID string, tag *osc.Tag) mockFunc {
	return func(s *MockCloudServices) {
		s.TagMock.EXPECT().
			ReadOwnedByTag(gomock.Any(), gomock.Eq(rsrcType), gomock.Eq(clusterID)).
			Return(tag, nil).MinTimes(1)
	}
}

func mockCreateVmBastion(vmId, subnetId string, securityGroupIds, privateIps []string, vmName, clientToken, imageId string, vmTags map[string]string) mockFunc {
	created := []osc.BlockDeviceMappingCreated{{
		DeviceName: "/dev/sda1",
		Bsu: osc.BsuCreated{
			VolumeId: defaultRootVolumeId,
		},
	}}
	return func(s *MockCloudServices) {
		s.ComputeMock.
			EXPECT().
			CreateVmBastion(gomock.Any(), gomock.Any(),
				gomock.Eq(subnetId), gomock.Eq(securityGroupIds), gomock.Eq(privateIps), gomock.Eq(vmName), gomock.Eq(clientToken), gomock.Eq(imageId), gomock.Eq(vmTags)).
			Return(&osc.Vm{
				VmId:                vmId,
				PrivateDnsName:      new(defaultPrivateDnsName),
				PrivateIp:           defaultPrivateIp,
				BlockDeviceMappings: created,
				State:               osc.VmStatePending,
			}, nil)
	}
}

func mockCreateNetPeering(netID, mgmtNetID string, mgmtAccountID *string, clusterID string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().CreateNetPeering(gomock.Any(), gomock.Eq(netID), gomock.Eq(mgmtNetID), gomock.Eq(mgmtAccountID), gomock.Eq(clusterID)).
			Return(&osc.NetPeering{
				NetPeeringId: "np-foo",
				State: osc.NetPeeringState{
					Name: osc.NetPeeringStateNamePendingAcceptance,
				},
			}, nil)
	}
}

func mockAcceptNetPeering() mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().AcceptNetPeering(gomock.Any(), gomock.Eq("np-foo")).
			Return(nil)
	}
}

func mockGetNetPeering(state osc.NetPeeringStateName) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().GetNetPeering(gomock.Any(), gomock.Eq("np-foo")).
			Return(&osc.NetPeering{
				NetPeeringId: "np-foo",
				State: osc.NetPeeringState{
					Name: state,
				},
			}, nil)
	}
}

func mockListNetPeerings(netId, cluster string, nps []osc.NetPeering) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().ListNetPeerings(gomock.Any(), gomock.Eq(netId), gomock.Eq(cluster)).
			Return(nps, nil)
	}
}

func mockCreateNetAccessPoint(netID, service, clusterID string, routeTables []string) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().CreateNetAccessPoint(gomock.Any(), gomock.Eq(netID), gomock.Eq("eu-west-2"), gomock.Eq(service), gomock.Eq(routeTables), gomock.Eq(clusterID)).
			Return(&osc.NetAccessPoint{}, nil)
	}
}

func mockGetNetAccessPoint(netID, service string, nap *osc.NetAccessPoint) mockFunc {
	return func(s *MockCloudServices) {
		s.NetMock.EXPECT().GetNetAccessPointFor(gomock.Any(), gomock.Eq(netID), gomock.Eq("eu-west-2"), gomock.Eq(service)).
			Return(nap, nil)
	}
}

func mockNoKeypairFound(name string) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().GetKeypair(gomock.Any(), gomock.Eq(name)).
			Return(nil, nil)
	}
}

func mockKeypairFound(name string, kp *osc.Keypair) mockFunc {
	kp.KeypairName = &name
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().GetKeypair(gomock.Any(), gomock.Eq(name)).
			Return(kp, nil)
	}
}

func mockCreateKeypair(name, clusterID string) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().CreateKeypair(gomock.Any(), gomock.Eq(name), gomock.Eq(clusterID)).
			Return(&osc.KeypairCreated{KeypairId: new("kp-foo"), KeypairName: &name, PrivateKey: new("privatekey")}, nil)
	}
}

func mockDeleteKeypair(name string) mockFunc {
	return func(s *MockCloudServices) {
		s.ComputeMock.EXPECT().DeleteKeypair(gomock.Any(), gomock.Eq(name)).
			Return(nil)
	}
}

func assertStatusClusterResources(rsrcs infrastructurev1beta2.OscClusterResources) assertOSCClusterFunc {
	return func(t *testing.T, c *infrastructurev1beta2.OscCluster) {
		t.Helper()
		assert.Equal(t, rsrcs, c.Status.Resources)
	}
}

func assertControlPlaneEndpoint(endpoint string, port int32) assertOSCClusterFunc {
	return func(t *testing.T, c *infrastructurev1beta2.OscCluster) {
		t.Helper()
		assert.Equal(t, endpoint, c.Spec.ControlPlaneEndpoint.Host)
		assert.Equal(t, port, c.Spec.ControlPlaneEndpoint.Port)
	}
}

func assertHasClusterFinalizer() assertOSCClusterFunc {
	return func(t *testing.T, c *infrastructurev1beta2.OscCluster) {
		t.Helper()
		assert.True(t, controllerutil.ContainsFinalizer(c, controllers.OscClusterFinalizer))
	}
}

func assertClusterReady(ready bool) assertOSCClusterFunc {
	return func(t *testing.T, c *infrastructurev1beta2.OscCluster) {
		t.Helper()
		assert.Equal(t, ready, c.Status.Ready)
		assert.Equal(t, ready, conditions.IsTrue(c, clusterv1.ReadyCondition))
	}
}
