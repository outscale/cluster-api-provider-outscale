/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package controllers_test

import (
	"log"
	"os"
	"reflect"
	"testing"

	"github.com/go-logr/stdr"
	infrastructurev1beta1 "github.com/outscale/cluster-api-provider-outscale/api/v1beta1"
	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	"github.com/outscale/cluster-api-provider-outscale/cloud/scope"
	"github.com/outscale/cluster-api-provider-outscale/cloud/services"
	"github.com/outscale/cluster-api-provider-outscale/cloud/services/net"
	"github.com/outscale/cluster-api-provider-outscale/controllers"
	"github.com/outscale/goutils/k8s/tags"
	"github.com/outscale/osc-sdk-go/services/osc/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func runClusterTest(t *testing.T, tc testcase) {
	t.Helper()
	stdr.SetVerbosity(5)
	ctrl.SetLogger(stdr.New(log.New(os.Stdout, "", log.Lshortfile)))
	c, oc := loadClusterSpecs(t, tc.clusterSpec, tc.clusterBaseSpec)
	for _, fn := range tc.clusterPatches {
		fn(oc)
	}
	fakeScheme := runtime.NewScheme()
	_ = corev1.AddToScheme(fakeScheme)
	_ = clientgoscheme.AddToScheme(fakeScheme)
	_ = clusterv1.AddToScheme(fakeScheme)
	_ = apiextensionsv1.AddToScheme(fakeScheme)
	_ = infrastructurev1beta1.AddToScheme(fakeScheme)
	_ = infrastructurev1beta2.AddToScheme(fakeScheme)
	kclient := fake.NewClientBuilder().WithScheme(fakeScheme).
		WithStatusSubresource(oc).WithObjects(c, oc).Build()
	mockCtrl := gomock.NewController(t)
	region := tc.region
	if region == "" {
		region = "eu-west-2"
	}
	cs := newMockCloudServices(mockCtrl, region)
	rec := controllers.OscClusterReconciler{
		Client:   kclient,
		Recorder: record.NewFakeRecorder(100),
		Tracker: &controllers.ClusterResourceTracker{
			Cloud: cs,
		},
		Cloud: cs,
		Metadata: services.Metadata{
			NetID:     "vpc-metadata",
			AccountID: "account-metadata",
		},
	}
	nsn := types.NamespacedName{
		Namespace: oc.Namespace,
		Name:      oc.Name,
	}
	step := &tc
	for step != nil {
		for _, fn := range step.mockFuncs {
			fn(cs)
		}
		for _, obj := range step.kubeObjects {
			err := kclient.Create(t.Context(), obj)
			require.NoError(t, err)
		}
		res, err := rec.Reconcile(t.Context(), ctrl.Request{NamespacedName: nsn})
		if step.hasError {
			require.Error(t, err)
			assert.Zero(t, res)
		} else {
			require.NoError(t, err)
			assert.Equal(t, step.requeue, res.RequeueAfter > 0 || res.Requeue)
		}
		var out infrastructurev1beta2.OscCluster
		err = kclient.Get(t.Context(), nsn, &out)
		switch {
		case step.assertDeleted:
			require.True(t, apierrors.IsNotFound(err), "resource must have been deleted")
		default:
			require.NoError(t, err, "resource was not found")
			for _, fn := range step.clusterAsserts {
				fn(t, &out)
			}
		}
		for _, fn := range step.tenantAsserts {
			fn(t, cs.tenant)
		}
		for _, obj := range step.kubeObjectAsserts {
			v := reflect.ValueOf(obj).Elem()
			loaded := reflect.New(v.Type()).Interface().(client.Object)
			err = kclient.Get(t.Context(), types.NamespacedName{
				Namespace: obj.GetNamespace(),
				Name:      obj.GetName(),
			}, loaded)
			require.NoError(t, err)
			assert.Equal(t, obj, loaded)
		}
		step = step.next
	}
}

func TestReconcileOSCCluster_Create(t *testing.T) {
	// disable random reconciliation of security groups
	scope.Rand = func() int { return 100 }

	tcs := []testcase{
		{
			name:        "[v1beta1] creating a cluster with an automatic config",
			clusterSpec: "v1beta1/base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"subnet-public/nat": "ipalloc-nat",
					},
				}),
				assertControlPlaneEndpoint("test-cluster-api-k8s.outscale.dev", 6443),
				assertClusterReady(true),
			},
			next: &testcase{
				name: "[v1beta1] A second run has all references in cache",
			},
		},
		{
			name:        "[v1beta1] an error occurs, cluster is not ready",
			clusterSpec: "v1beta1/base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCantCreateNet(),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertClusterReady(false),
			},
			hasError: true,
		},
		{
			name:        "[v1beta2] creating a cluster with an automatic config",
			clusterSpec: "v1beta2/base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"subnet-public/nat": "ipalloc-nat",
					},
				}),
				assertControlPlaneEndpoint("test-cluster-api-k8s.outscale.dev", 6443),
			},
			next: &testcase{
				name: "[v1beta2] A second run has all references in cache",
			},
		},
		{
			name:            "[v1beta1] creating a cluster with a automatic config and a bastion",
			clusterSpec:     "v1beta1/base-bastion",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.2.0/24", 22, 22),

				mockGetSecurityGroupFromName("test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Bastion securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleBastion}, "sg-bastion"),
				mockCreateSecurityGroupRule("sg-bastion", "Inbound", "tcp", "0.0.0.0/0", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "tcp", "10.0.0.0/16", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "-1", "0.0.0.0/0", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockGetVmFromClientToken("bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreatePublicIp("Bastion for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-bastion", "1.2.3.4"),
				mockCreateVmBastion("i-bastion", "subnet-public", []string{"sg-bastion"}, []string{}, "Bastion for test-cluster-api", "bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", "ami-bastion", map[string]string{"osc.fcu.eip.auto-attach": "1.2.3.4"}),
			},
			requeue: true,
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
						"test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520":      "sg-bastion",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"bastion":           "ipalloc-bastion",
						"subnet-public/nat": "ipalloc-nat",
					},
					Bastion: map[string]string{
						"default": "i-bastion",
					},
				}),
			},
		},
		{
			name:            "[v1beta1] creating a automatic config with a bastion and IP restriction",
			clusterSpec:     "v1beta1/base-bastion",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchRestrictFromIP("1.2.3.4/32", "2.3.4.5/32"),
				patchRestrictToIP("3.4.5.6/32", "5.6.7.8/32"),
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockListNatServices("vpc-foo", []osc.NatService{{
					PublicIps: []osc.PublicIpLight{{
						PublicIp: "6.7.8.9",
					}},
				}}),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "1.2.3.4/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "2.3.4.5/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "6.7.8.9/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.2.0/24", 22, 22),

				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "3.4.5.6/32", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "5.6.7.8/32", -1, -1),

				mockGetSecurityGroupFromName("test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Bastion securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleBastion}, "sg-bastion"),
				mockCreateSecurityGroupRule("sg-bastion", "Inbound", "tcp", "1.2.3.4/32", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Inbound", "tcp", "2.3.4.5/32", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "tcp", "10.0.0.0/16", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "-1", "3.4.5.6/32", -1, -1),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "-1", "5.6.7.8/32", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "6.7.8.9"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockGetVmFromClientToken("bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreatePublicIp("Bastion for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-bastion", "7.8.9.10"),
				mockCreateVmBastion("i-bastion", "subnet-public", []string{"sg-bastion"}, []string{}, "Bastion for test-cluster-api", "bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", "ami-bastion", map[string]string{"osc.fcu.eip.auto-attach": "7.8.9.10"}),
			},
			requeue: true,
		},
		{
			name:            "[v1beta1] creating a config with manual SGs, a bastion and IP restriction",
			clusterSpec:     "v1beta1/base-bastion",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchRestrictFromIP("1.2.3.4/32", "2.3.4.5/32"),
				patchRestrictToIP("3.4.5.6/32", "5.6.7.8/32"),
				patchManualSGs([]infrastructurev1beta2.OscSecurityGroup{
					{
						Name:  "test-cluster-api-bastion",
						Roles: []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleBastion},
					}, {
						Name:  "test-cluster-api-lb",
						Roles: []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer},
					}, {
						Name:  "test-cluster-api-worker",
						Roles: []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
					}, {
						Name:  "test-cluster-api-controlplane",
						Roles: []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
					}, {
						Name:  "test-cluster-api-node",
						Roles: []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker},
						Tag:   "OscK8sMainSG",
					},
				}),
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockListNatServices("vpc-foo", []osc.NatService{{
					PublicIps: []osc.PublicIpLight{{
						PublicIp: "6.7.8.9",
					}},
				}}),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "1.2.3.4/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "2.3.4.5/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "6.7.8.9/32", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),

				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "3.4.5.6/32", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "5.6.7.8/32", -1, -1),

				mockGetSecurityGroupFromName("test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleBastion}, "sg-bastion"),
				mockCreateSecurityGroupRule("sg-bastion", "Inbound", "tcp", "1.2.3.4/32", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Inbound", "tcp", "2.3.4.5/32", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "-1", "3.4.5.6/32", -1, -1),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "-1", "5.6.7.8/32", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "6.7.8.9"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockGetVmFromClientToken("bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreatePublicIp("Bastion for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-bastion", "7.8.9.10"),
				mockCreateVmBastion("i-bastion", "subnet-public", []string{"sg-bastion"}, []string{}, "Bastion for test-cluster-api", "bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", "ami-bastion", map[string]string{"osc.fcu.eip.auto-attach": "7.8.9.10"}),
			},
			requeue: true,
		},
		{
			name:            "[v1beta1] the default outbound rule can be disabled",
			clusterSpec:     "v1beta1/base-bastion",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchRestrictFromIP("1.2.3.4/32", "2.3.4.5/32"),
				patchRestrictToIP(""),
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockListNatServices("vpc-foo", []osc.NatService{{
					PublicIps: []osc.PublicIpLight{{
						PublicIp: "5.6.7.8",
					}},
				}}),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "1.2.3.4/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "2.3.4.5/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "5.6.7.8/32", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.2.0/24", 22, 22),

				mockGetSecurityGroupFromName("test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Bastion securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleBastion}, "sg-bastion"),
				mockCreateSecurityGroupRule("sg-bastion", "Inbound", "tcp", "1.2.3.4/32", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Inbound", "tcp", "2.3.4.5/32", 22, 22),
				mockCreateSecurityGroupRule("sg-bastion", "Outbound", "tcp", "10.0.0.0/16", 22, 22),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockGetVmFromClientToken("bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreatePublicIp("Bastion for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-bastion", "1.2.3.4"),
				mockCreateVmBastion("i-bastion", "subnet-public", []string{"sg-bastion"}, []string{}, "Bastion for test-cluster-api", "bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", "ami-bastion", map[string]string{"osc.fcu.eip.auto-attach": "1.2.3.4"}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta1] creating a multiaz cluster with a automatic config",
			clusterSpec: "v1beta1/base",
			clusterPatches: []patchOSCClusterFunc{
				patchSubregions("eu-west-2a", "eu-west-2b"),
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp-2a"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw-2a"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public-2a"),
				mockGetSubnetFromNet("vpc-foo", "10.0.7.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.7.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2b", "subnet-kcp-2b"),
				mockGetSubnetFromNet("vpc-foo", "10.0.6.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.6.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2b", "subnet-kw-2b"),
				mockGetSubnetFromNet("vpc-foo", "10.0.5.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.5.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2b", "subnet-public-2b"),

				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.6.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.7.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.7.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.7.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.7.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.7.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.7.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public-2a"),
				mockLinkRouteTable("rtb-public-2a", "subnet-public-2a"),
				mockCreateRoute("rtb-public-2a", "0.0.0.0/0", "igw-foo", "gateway"),

				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2b", "rtb-public-2b"),
				mockLinkRouteTable("rtb-public-2b", "subnet-public-2b"),
				mockCreateRoute("rtb-public-2b", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public-2a", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat-2a", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat-2a", "subnet-public-2a", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo-2a"),

				mockGetNatServiceFromSubnet("subnet-public-2b", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2b", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat-2b", "1.2.3.5"),
				mockCreateNatService("ipalloc-nat-2b", "subnet-public-2b", "Nat service for test-cluster-api/eu-west-2b", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo-2b"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public-2a", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public-2a"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-public-2b", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public-2b"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),

				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp-2a"),
				mockLinkRouteTable("rtb-kcp-2a", "subnet-kcp-2a"),
				mockCreateRoute("rtb-kcp-2a", "0.0.0.0/0", "nat-foo-2a", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw-2a"),
				mockLinkRouteTable("rtb-kw-2a", "subnet-kw-2a"),
				mockCreateRoute("rtb-kw-2a", "0.0.0.0/0", "nat-foo-2a", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2b", "rtb-kcp-2b"),
				mockLinkRouteTable("rtb-kcp-2b", "subnet-kcp-2b"),
				mockCreateRoute("rtb-kcp-2b", "0.0.0.0/0", "nat-foo-2b", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2b", "rtb-kw-2b"),
				mockLinkRouteTable("rtb-kw-2b", "subnet-kw-2b"),
				mockCreateRoute("rtb-kw-2b", "0.0.0.0/0", "nat-foo-2b", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public-2a", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta1] reusing a network",
			clusterSpec:     "v1beta1/reuse-net",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),

				mockSubnetFound("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-public"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
					},
				}),
				assertControlPlaneEndpoint("test-cluster-api-k8s.outscale.dev", 6443),
			},
		},
		{
			name:            "[v1beta1] reusing a network, net is not created if missing",
			clusterSpec:     "v1beta1/reuse-net",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockGetNet("vpc-foo", nil),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertClusterReady(false),
			},
			hasError: true,
		},
		{
			name:            "[v1beta1] reusing a network, subnet is not created if missing",
			clusterSpec:     "v1beta1/reuse-net",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),
				mockGetSubnet("subnet-public", nil),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertClusterReady(false),
			},
			hasError: true,
		},
		{
			name:            "[v1beta1] reusing net + security groups",
			clusterSpec:     "v1beta1/reuse-all",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),

				mockSubnetFound("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-public"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{}),
				assertControlPlaneEndpoint("test-cluster-api-k8s.outscale.dev", 6443),
				assertClusterReady(true),
			},
		},
		{
			name:           "[v1beta1] using NAT IPs from a pool",
			clusterSpec:    "v1beta1/base",
			clusterPatches: []patchOSCClusterFunc{patchNATIPFromPool("pool-foo")},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockListPublicIpsFromPool("pool-foo", []osc.PublicIp{{PublicIpId: "ipalloc-nat"}}),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"subnet-public/nat": "ipalloc-nat",
					},
				}),
				assertControlPlaneEndpoint("test-cluster-api-k8s.outscale.dev", 6443),
			},
			next: &testcase{
				name: "[v1beta1] A second run has all references in cache",
			},
		},
		{
			name:           "[v1beta1] disabling LBU",
			clusterSpec:    "v1beta1/base",
			clusterPatches: []patchOSCClusterFunc{patchDisableLB()},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat-2a", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat-2a", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertControlPlaneEndpoint("api.example.com", 443),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"subnet-public/nat": "ipalloc-nat-2a",
					},
				}),
			},
			next: &testcase{
				name: "[v1beta1] A second run has all references in cache",
			},
		},
		{
			name:        "[v1beta2] creating a cluster with a keypair, a secret is created with the default name",
			clusterSpec: "v1beta2/base",
			clusterPatches: []patchOSCClusterFunc{
				patchCreateKeypair(infrastructurev1beta2.OscKeypair{
					Name: "keypair-name",
				}),
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockNoKeypairFound("keypair-name"),
				mockCreateKeypair("keypair-name", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			kubeObjectAsserts: []client.Object{
				&corev1.Secret{
					Name: "test-cluster-api-keypair", Namespace: "cluster-api-test",
					ResourceVersion: "1",
					Immutable:       new(true),
					Type:            corev1.SecretTypeSSHAuth,
					Data: map[string][]byte{
						corev1.SSHAuthPrivateKey: []byte("privatekey"),
					},
				},
			},
		},
		{
			name:        "[v1beta2] creating a cluster with a keypair, no secret is present but a kp belonging to the cluster exists, it is recreated",
			clusterSpec: "v1beta2/base",
			clusterPatches: []patchOSCClusterFunc{
				patchCreateKeypair(infrastructurev1beta2.OscKeypair{
					Name: "keypair-name",
				}),
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockKeypairFound("keypair-name", &osc.Keypair{Tags: &[]osc.ResourceTag{{
					Key:   tags.ClusterIDKey("9e1db9c4-bf0a-4583-8999-203ec002c520"),
					Value: string(tags.ResourceLifecycleOwned),
				}}}),
				mockDeleteKeypair("keypair-name"),
				mockCreateKeypair("keypair-name", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			kubeObjectAsserts: []client.Object{
				&corev1.Secret{
					Name: "test-cluster-api-keypair", Namespace: "cluster-api-test",
					ResourceVersion: "1",
					Immutable:       new(true),
					Type:            corev1.SecretTypeSSHAuth,
					Data: map[string][]byte{
						corev1.SSHAuthPrivateKey: []byte("privatekey"),
					},
				},
			},
		},
		{
			name:        "[v1beta2] creating a cluster with a keypair, no keypair is created if secret already exists",
			clusterSpec: "v1beta2/base",
			clusterPatches: []patchOSCClusterFunc{
				patchCreateKeypair(infrastructurev1beta2.OscKeypair{
					Name: "keypair-name",
				}),
			},
			kubeObjects: []client.Object{
				&corev1.Secret{
					Name: "test-cluster-api-keypair", Namespace: "cluster-api-test",
					Immutable: new(true),
					Type:      corev1.SecretTypeSSHAuth,
					Data: map[string][]byte{
						corev1.SSHAuthPrivateKey: []byte("privatekey"),
					},
				},
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:        "[v1beta2] creating a cluster with a keypair, a secret is created with the right name",
			clusterSpec: "v1beta2/base",
			clusterPatches: []patchOSCClusterFunc{
				patchCreateKeypair(infrastructurev1beta2.OscKeypair{
					Name:       "keypair-name",
					SecretName: "keypair-secret",
				}),
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),
				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRoute("rtb-public", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetNatServiceFromSubnet("subnet-public", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nat", "1.2.3.4"),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foo"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-foo", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-foo", "nat"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockNoKeypairFound("keypair-name"),
				mockCreateKeypair("keypair-name", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			kubeObjectAsserts: []client.Object{
				&corev1.Secret{
					Name: "keypair-secret", Namespace: "cluster-api-test",
					ResourceVersion: "1",
					Immutable:       new(true),
					Type:            corev1.SecretTypeSSHAuth,
					Data: map[string][]byte{
						corev1.SSHAuthPrivateKey: []byte("privatekey"),
					},
				},
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runClusterTest(t, tc)
		})
	}
}

func TestReconcileOSCCluster_Multitenant(t *testing.T) {
	// disable random reconciliation of security groups
	scope.Rand = func() int { return 100 }

	d := t.TempDir()
	filepath := d + "tenant.json"
	err := os.WriteFile(filepath, []byte(`{
  "default": {
    "access_key": "ak_default",
    "secret_key": "sk_default",
    "region": "region_default"
  },
  "alt": {
    "access_key": "ak_alt",
    "secret_key": "sk_alt",
    "region": "region_alt"
  }
}`), 0o640)
	require.NoError(t, err)
	tcs := []testcase{
		{
			name:            "[v1beta1] using the default credentials",
			clusterSpec:     "v1beta1/reuse-all",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),

				mockSubnetFound("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-public"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			tenantAsserts: []assertTenantFunc{
				assertDefaultTenant(),
			},
		},
		{
			name:            "[v1beta1] using the credentials from a secret",
			clusterSpec:     "v1beta1/reuse-all",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchUseCredentials(infrastructurev1beta2.OscCredentials{
					FromSecret: "secret-tenant",
				}),
			},
			kubeObjects: []client.Object{
				&corev1.Secret{
					Name:      "secret-tenant",
					Namespace: "cluster-api-test",
					Data: map[string][]byte{
						"access_key": []byte("ak_secret"),
						"secret_key": []byte("sk_secret"),
						"region":     []byte("region_secret"),
					},
				},
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),

				mockSubnetFound("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-public"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			tenantAsserts: []assertTenantFunc{
				assertTenant("ak_secret", "sk_secret", "region_secret"),
			},
		},
		{
			name:            "[v1beta1] using the credentials from a file (default profile)",
			clusterSpec:     "v1beta1/reuse-all",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchUseCredentials(infrastructurev1beta2.OscCredentials{
					FromFile: filepath,
				}),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),

				mockSubnetFound("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-public"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			tenantAsserts: []assertTenantFunc{
				assertTenant("ak_default", "sk_default", "region_default"),
			},
		},
		{
			name:            "[v1beta1] using the credentials from a file (alt profile)",
			clusterSpec:     "v1beta1/reuse-all",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchUseCredentials(infrastructurev1beta2.OscCredentials{
					FromFile: filepath,
					Profile:  "alt",
				}),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),

				mockSubnetFound("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-public"),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			tenantAsserts: []assertTenantFunc{
				assertTenant("ak_alt", "sk_alt", "region_alt"),
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runClusterTest(t, tc)
		})
	}
}

func TestReconcileOSCCluster_MultiVPC(t *testing.T) {
	tcs := []testcase{
		{
			name:            "[v1beta2] multi VPC/AZ cluster",
			clusterSpec:     "v1beta2/multiaz",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockCreateNet("10.1.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-bar"),

				mockGetSubnetFromNet("vpc-foo", "10.0.7.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.7.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2b", "subnet-kcpb1"),
				mockGetSubnetFromNet("vpc-foo", "10.0.6.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.6.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2b", "subnet-kwb1"),
				mockGetSubnetFromNet("vpc-foo", "10.0.5.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.5.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2b", "subnet-publicb1"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcpa1"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kwa1"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-publica1"),

				mockGetSubnetFromNet("vpc-bar", "10.1.7.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.1.7.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2b", "subnet-kcpb2"),
				mockGetSubnetFromNet("vpc-bar", "10.1.6.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.1.6.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2b", "subnet-kwb2"),
				mockGetSubnetFromNet("vpc-bar", "10.1.5.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.1.5.0/24",
					Subregion: "eu-west-2b",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleNat},
				}, "vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2b", "subnet-publicb2"),
				mockGetSubnetFromNet("vpc-bar", "10.1.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.1.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcpa2"),
				mockGetSubnetFromNet("vpc-bar", "10.1.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.1.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kwa2"),
				mockGetSubnetFromNet("vpc-bar", "10.1.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.1.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleNat},
				}, "vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-publica2"),

				mockGetInternetServiceForNet("vpc-foo", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-foo"),
				mockLinkInternetService("igw-foo", "vpc-foo"),
				mockGetInternetServiceForNet("vpc-bar", nil),
				mockCreateInternetService("Internet Service for test-cluster-api", "9e1db9c4-bf0a-4583-8999-203ec002c520", "igw-bar"),
				mockLinkInternetService("igw-bar", "vpc-bar"),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-publica1"),
				mockLinkRouteTable("rtb-publica1", "subnet-publica1"),
				mockCreateRoute("rtb-publica1", "0.0.0.0/0", "igw-foo", "gateway"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2b", "rtb-publicb1"),
				mockLinkRouteTable("rtb-publicb1", "subnet-publicb1"),
				mockCreateRoute("rtb-publicb1", "0.0.0.0/0", "igw-foo", "gateway"),

				mockGetRouteTablesFromNet("vpc-bar", nil),
				mockCreateRouteTable("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-publica2"),
				mockLinkRouteTable("rtb-publica2", "subnet-publica2"),
				mockCreateRoute("rtb-publica2", "0.0.0.0/0", "igw-bar", "gateway"),
				mockCreateRouteTable("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2b", "rtb-publicb2"),
				mockLinkRouteTable("rtb-publicb2", "subnet-publicb2"),
				mockCreateRoute("rtb-publicb2", "0.0.0.0/0", "igw-bar", "gateway"),

				mockGetNatServiceFromSubnet("subnet-publica1", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nata1", "1.2.3.4"),
				mockCreateNatService("ipalloc-nata1", "subnet-publica1", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-fooa"),
				mockGetNatServiceFromSubnet("subnet-publicb1", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2b", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-natb1", "1.2.3.5"),
				mockCreateNatService("ipalloc-natb1", "subnet-publicb1", "Nat service for test-cluster-api/eu-west-2b", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-foob"),

				mockGetNatServiceFromSubnet("subnet-publica2", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-nata2", "1.2.3.4"),
				mockCreateNatService("ipalloc-nata2", "subnet-publica2", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-bara"),
				mockGetNatServiceFromSubnet("subnet-publicb2", nil),
				mockCreatePublicIp("Nat service for test-cluster-api/eu-west-2b", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-natb2", "1.2.3.5"),
				mockCreateNatService("ipalloc-natb2", "subnet-publicb2", "Nat service for test-cluster-api/eu-west-2b", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-barb"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-publica1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publica1"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-publicb1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publicb1"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),
				mockGetRouteTablesFromNet("vpc-bar", []osc.RouteTable{
					{
						RouteTableId: "rtb-publica2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publica2"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-publicb2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publicb2"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
				}),

				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcpa1"),
				mockLinkRouteTable("rtb-kcpa1", "subnet-kcpa1"),
				mockCreateRoute("rtb-kcpa1", "0.0.0.0/0", "nat-fooa", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kwa1"),
				mockLinkRouteTable("rtb-kwa1", "subnet-kwa1"),
				mockCreateRoute("rtb-kwa1", "0.0.0.0/0", "nat-fooa", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2b", "rtb-kcpb1"),
				mockLinkRouteTable("rtb-kcpb1", "subnet-kcpb1"),
				mockCreateRoute("rtb-kcpb1", "0.0.0.0/0", "nat-foob", "nat"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2b", "rtb-kwb1"),
				mockLinkRouteTable("rtb-kwb1", "subnet-kwb1"),
				mockCreateRoute("rtb-kwb1", "0.0.0.0/0", "nat-foob", "nat"),

				mockCreateRouteTable("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcpa2"),
				mockLinkRouteTable("rtb-kcpa2", "subnet-kcpa2"),
				mockCreateRoute("rtb-kcpa2", "0.0.0.0/0", "nat-bara", "nat"),
				mockCreateRouteTable("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kwa2"),
				mockLinkRouteTable("rtb-kwa2", "subnet-kwa2"),
				mockCreateRoute("rtb-kwa2", "0.0.0.0/0", "nat-bara", "nat"),
				mockCreateRouteTable("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2b", "rtb-kcpb2"),
				mockLinkRouteTable("rtb-kcpb2", "subnet-kcpb2"),
				mockCreateRoute("rtb-kcpb2", "0.0.0.0/0", "nat-barb", "nat"),
				mockCreateRouteTable("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2b", "rtb-kwb2"),
				mockLinkRouteTable("rtb-kwb2", "subnet-kwb2"),
				mockCreateRoute("rtb-kwb2", "0.0.0.0/0", "nat-barb", "nat"),

				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNetPeering("vpc-foo", "vpc-bar", nil, "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockAcceptNetPeering(),
				mockGetNetPeering("active"),
				mockGetRouteTablesFromNet("vpc-bar", []osc.RouteTable{
					{RouteTableId: "rtb-publica2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publica2"}}},
					{RouteTableId: "rtb-publicb2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publicb2"}}},
					{RouteTableId: "rtb-kwa2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kwa2"}}},
					{RouteTableId: "rtb-kwb2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kwb2"}}},
					{RouteTableId: "rtb-kcpa2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcpa2"}}},
					{RouteTableId: "rtb-kcpb2", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcpb2"}}},
				}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-publica1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publica1"}}},
					{RouteTableId: "rtb-publicb1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-publicb1"}}},
					{RouteTableId: "rtb-kwa1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kwa1"}}},
					{RouteTableId: "rtb-kwb1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kwb1"}}},
					{RouteTableId: "rtb-kcpa1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcpa1"}}},
					{RouteTableId: "rtb-kcpb1", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcpb1"}}},
				}),
				mockCreateRoute("rtb-publica1", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-publicb1", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kwa1", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kwb1", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcpa1", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcpb1", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-publica2", "10.0.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-publicb2", "10.0.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kwa2", "10.0.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kwb2", "10.0.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcpa2", "10.0.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcpb2", "10.0.0.0/16", "np-foo", "netPeering"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw1"),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.6.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.6.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.4.0/24", 1024, 65535),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.7.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.7.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.7.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.7.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.0.7.0/24", 1024, 65535),
				mockCreateSecurityGroupRule("sg-kw1", "Inbound", "tcp", "10.1.7.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp1"),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.1.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.1.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.0.7.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.1.7.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.1.4.0/24", 2378, 2380),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.0.7.0/24", 2378, 2380),
				mockCreateSecurityGroupRule("sg-kcp1", "Inbound", "tcp", "10.1.7.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb1"),
				mockCreateSecurityGroupRule("sg-lb1", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb1", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb1", "Outbound", "tcp", "10.1.4.0/24", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb1", "Outbound", "tcp", "10.0.7.0/24", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb1", "Outbound", "tcp", "10.1.7.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node1"),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.1.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.1.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.1.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.1.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.1.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "4", "10.0.0.0/16", -1, -1),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "4", "10.1.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node1", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "icmp", "10.1.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.1.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.1.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.1.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "udp", "10.1.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node1", "Inbound", "tcp", "10.1.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node1", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node1", "Outbound", "-1", "10.0.0.0/16", -1, -1),
				mockCreateSecurityGroupRule("sg-node1", "Outbound", "-1", "10.1.0.0/16", -1, -1),

				mockGetSecurityGroupFromName("10.1.0.0/16-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "10.1.0.0/16-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw2"),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.6.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.6.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.4.0/24", 1024, 65535),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.7.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.7.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.7.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.7.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.0.7.0/24", 1024, 65535),
				mockCreateSecurityGroupRule("sg-kw2", "Inbound", "tcp", "10.1.7.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("10.1.0.0/16-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "10.1.0.0/16-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp2"),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.1.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.1.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.0.7.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.1.7.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.1.4.0/24", 2378, 2380),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.0.7.0/24", 2378, 2380),
				mockCreateSecurityGroupRule("sg-kcp2", "Inbound", "tcp", "10.1.7.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("10.1.0.0/16-loadbalancer-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "10.1.0.0/16-loadbalancer-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb2"),
				mockCreateSecurityGroupRule("sg-lb2", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb2", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb2", "Outbound", "tcp", "10.1.4.0/24", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb2", "Outbound", "tcp", "10.0.7.0/24", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb2", "Outbound", "tcp", "10.1.7.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("10.1.0.0/16-controlplane-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-bar", "9e1db9c4-bf0a-4583-8999-203ec002c520", "10.1.0.0/16-controlplane-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node2"),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.1.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.1.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.1.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.1.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.1.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "4", "10.0.0.0/16", -1, -1),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "4", "10.1.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node2", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "icmp", "10.1.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.1.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.1.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.1.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "udp", "10.1.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node2", "Inbound", "tcp", "10.1.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node2", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node2", "Outbound", "-1", "10.0.0.0/16", -1, -1),
				mockCreateSecurityGroupRule("sg-node2", "Outbound", "-1", "10.1.0.0/16", -1, -1),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-publica1", "sg-lb1"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runClusterTest(t, tc)
		})
	}
}

func TestReconcileOSCCluster_Airgap(t *testing.T) {
	// disable random reconciliation of security groups
	scope.Rand = func() int { return 100 }

	d := t.TempDir()
	filepath := d + "tenant.json"
	err := os.WriteFile(filepath, []byte(`{
  "default": {
    "access_key": "ak_default",
    "secret_key": "sk_default",
    "region": "region_default"
  },
  "mgmt": {
    "access_key": "ak_mgmt",
    "secret_key": "sk_mgmt",
    "region": "region_mgmt"
  }
}`), 0o640)
	require.NoError(t, err)

	tcs := []testcase{
		{
			name:            "[v1beta2] creating an airgapped cluster",
			clusterSpec:     "v1beta2/airgap",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),

				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNetPeering("vpc-foo", "vpc-mgmt", new("mgmt"), "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockAcceptNetPeering(),
				mockGetNetPeering("active"),
				mockGetRouteTablesFromNet("vpc-mgmt", []osc.RouteTable{
					{RouteTableId: "rtb-mgmt", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
				}),
				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockCreateRoute("rtb-mgmt", "10.0.0.0/16", "np-foo", "netPeering"),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockCreateRoute("rtb-public", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcp", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kw", "10.1.0.0/16", "np-foo", "netPeering"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockGetNetAccessPoint("vpc-foo", "api", nil),
				mockCreateNetAccessPoint("vpc-foo", "api", "9e1db9c4-bf0a-4583-8999-203ec002c520", []string{"rtb-kw", "rtb-kcp"}),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta2] when retrying on a non accepted netpeering, the netpeering is accepted and routed and creation continues",
			clusterSpec:     "v1beta2/airgap",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.Net{{NetId: "vpc-foo", IpRange: "10.0.0.0/16"}}),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", &osc.Subnet{SubnetId: "subnet-kcp"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", &osc.Subnet{SubnetId: "subnet-kw"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", &osc.Subnet{SubnetId: "subnet-public"}),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24", "10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),

				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.NetPeering{
					{NetPeeringId: "np-foo", AccepterNet: osc.AccepterNet{AccountId: new("mgmt"), NetId: new("vpc-mgmt")}, State: osc.NetPeeringState{Name: osc.NetPeeringStateNamePendingAcceptance}},
				}),
				mockAcceptNetPeering(),
				mockGetNetPeering("active"),
				mockGetRouteTablesFromNet("vpc-mgmt", []osc.RouteTable{
					{RouteTableId: "rtb-mgmt"},
				}),
				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockCreateRoute("rtb-mgmt", "10.0.0.0/16", "np-foo", "netPeering"),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public"},
					{RouteTableId: "rtb-kcp"},
					{RouteTableId: "rtb-kw"},
				}),
				mockCreateRoute("rtb-public", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcp", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kw", "10.1.0.0/16", "np-foo", "netPeering"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockGetNetAccessPoint("vpc-foo", "api", &osc.NetAccessPoint{}),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta2] routes are not recreated if they already exist",
			clusterSpec:     "v1beta2/airgap",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.Net{{NetId: "vpc-foo", IpRange: "10.0.0.0/16"}}),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", &osc.Subnet{SubnetId: "subnet-kcp"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", &osc.Subnet{SubnetId: "subnet-kw"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", &osc.Subnet{SubnetId: "subnet-public"}),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24", "10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),

				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.NetPeering{
					{NetPeeringId: "np-foo", AccepterNet: osc.AccepterNet{AccountId: new("mgmt"), NetId: new("vpc-mgmt")}, State: osc.NetPeeringState{Name: osc.NetPeeringStateNameActive}},
				}),
				mockGetNetPeering(osc.NetPeeringStateNameActive),
				mockGetRouteTablesFromNet("vpc-mgmt", []osc.RouteTable{
					{RouteTableId: "rtb-mgmt", Routes: []osc.Route{{NetPeeringId: new("np-foo")}}},
				}),
				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", Routes: []osc.Route{{NetPeeringId: new("np-foo")}}},
					{RouteTableId: "rtb-kcp", Routes: []osc.Route{{NetPeeringId: new("np-foo")}}},
					{RouteTableId: "rtb-kw", Routes: []osc.Route{{NetPeeringId: new("np-foo")}}},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockGetNetAccessPoint("vpc-foo", "api", &osc.NetAccessPoint{}),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta2] reconciliation stops when a route overlaps in the management cluster",
			clusterSpec:     "v1beta2/airgap",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.Net{{NetId: "vpc-foo", IpRange: "10.0.0.0/16"}}),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", &osc.Subnet{SubnetId: "subnet-kcp"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", &osc.Subnet{SubnetId: "subnet-kw"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", &osc.Subnet{SubnetId: "subnet-public"}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),

				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.NetPeering{
					{NetPeeringId: "np-foo", AccepterNet: osc.AccepterNet{AccountId: new("mgmt"), NetId: new("vpc-mgmt")}, State: osc.NetPeeringState{Name: osc.NetPeeringStateNameActive}},
				}),
				mockGetNetPeering(osc.NetPeeringStateNameActive),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", Routes: []osc.Route{{NetPeeringId: new("np-foo")}}},
					{RouteTableId: "rtb-kcp", Routes: []osc.Route{{NetPeeringId: new("np-foo")}}},
					{RouteTableId: "rtb-kw", Routes: []osc.Route{{NetPeeringId: new("np-foo")}}},
				}),
				mockGetRouteTablesFromNet("vpc-mgmt", []osc.RouteTable{
					{RouteTableId: "rtb-mgmt", Routes: []osc.Route{{DestinationIpRange: "10.0.0.0/16"}}},
				}),
				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
			},
		},
		{
			name:            "[v1beta2] reconciliation stops when a route overlaps in the workload cluster",
			clusterSpec:     "v1beta2/airgap",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.Net{{NetId: "vpc-foo", IpRange: "10.0.0.0/16"}}),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", &osc.Subnet{SubnetId: "subnet-kcp"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", &osc.Subnet{SubnetId: "subnet-kw"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", &osc.Subnet{SubnetId: "subnet-public"}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),

				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.NetPeering{
					{NetPeeringId: "np-foo", AccepterNet: osc.AccepterNet{AccountId: new("mgmt"), NetId: new("vpc-mgmt")}, State: osc.NetPeeringState{Name: osc.NetPeeringStateNameActive}},
				}),
				mockGetNetPeering(osc.NetPeeringStateNameActive),
				mockGetRouteTablesFromNet("vpc-mgmt", []osc.RouteTable{
					{RouteTableId: "rtb-mgmt"},
				}),
				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockCreateRoute("rtb-mgmt", "10.0.0.0/16", "np-foo", "netPeering"),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", Routes: []osc.Route{{DestinationIpRange: "10.1.0.0/16"}}},
					{RouteTableId: "rtb-kcp"},
					{RouteTableId: "rtb-kw"},
				}),
			},
		},
		{
			name:            "[v1beta2] netpeering can be based on management metadata",
			clusterSpec:     "v1beta2/airgap-metadata",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),

				mockGetNet("vpc-metadata", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNetPeering("vpc-foo", "vpc-metadata", new("account-metadata"), "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockAcceptNetPeering(),
				mockGetNetPeering("active"),
				mockGetRouteTablesFromNet("vpc-metadata", []osc.RouteTable{
					{RouteTableId: "rtb-metadata", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
				}),
				mockGetNet("vpc-metadata", &osc.Net{IpRange: "10.1.0.0/16"}),
				mockCreateRoute("rtb-metadata", "10.0.0.0/16", "np-foo", "netPeering"),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockCreateRoute("rtb-public", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcp", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kw", "10.1.0.0/16", "np-foo", "netPeering"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockGetNetAccessPoint("vpc-foo", "api", nil),
				mockCreateNetAccessPoint("vpc-foo", "api", "9e1db9c4-bf0a-4583-8999-203ec002c520", []string{"rtb-kw", "rtb-kcp"}),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta2] netpeering can target an OscCluster",
			clusterSpec:     "v1beta2/airgap-caposc",
			clusterBaseSpec: "base",
			kubeObjects: []client.Object{
				&infrastructurev1beta2.OscCluster{
					Name:      "peerClusterName",
					Namespace: "peerClusterNamespace",
					Spec: infrastructurev1beta2.OscClusterSpec{
						Credentials: &infrastructurev1beta2.OscCredentials{
							FromSecret: "peerCredentials",
						},
					},
					Status: infrastructurev1beta2.OscClusterStatus{
						Resources: infrastructurev1beta2.OscClusterResources{
							Net: map[string]string{"10.1.0.0/16": "vpc-peer"},
						},
					},
				},
				&corev1.Secret{
					Name:      "peerCredentials",
					Namespace: "peerClusterNamespace",
					Data: map[string][]byte{
						"access_key": []byte("ak_peer"),
						"secret_key": []byte("sk_peer"),
						"region":     []byte("region_peer"),
					},
				},
			},
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNet("10.0.0.0/16", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Net for test-cluster-api", "vpc-foo"),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.4.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "subnet-kcp"),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.3.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "subnet-kw"),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", nil),
				mockCreateSubnet(infrastructurev1beta2.OscSubnet{
					IpRange:   "10.0.2.0/24",
					Subregion: "eu-west-2a",
					Roles:     []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer, infrastructurev1beta2.RoleBastion, infrastructurev1beta2.RoleNat},
				}, "vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "subnet-public"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Worker securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker}, "sg-kw"),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.3.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 10250, 10250),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 443, 443),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", 1024, 65535),

				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Controlplane securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane}, "sg-kcp"),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 10250, 10252),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.0.0/16", 6443, 6443),
				mockCreateSecurityGroupRule("sg-kcp", "Inbound", "tcp", "10.0.4.0/24", 2378, 2380),

				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"LB securityGroup for test-cluster-api", "", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleLoadBalancer}, "sg-lb"),
				mockCreateSecurityGroupRule("sg-lb", "Inbound", "tcp", "0.0.0.0/0", 6443, 6443),
				mockCreateSecurityGroupRule("sg-lb", "Outbound", "tcp", "10.0.4.0/24", 6443, 6443),

				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateSecurityGroup("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520",
					"Node securityGroup for test-cluster-api", "OscK8sMainSG", []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleControlPlane, infrastructurev1beta2.RoleWorker}, "sg-node"),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 179, 179),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 4789, 4789),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 5473, 5473),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8285, 8285),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51820, 51821),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "4", "10.0.0.0/16", -1, -1),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "icmp", "10.0.0.0/16", 8, 8),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4240, 4240),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 4244, 4244),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 8472, 8472),
				mockCreateSecurityGroupRule("sg-node", "Inbound", "udp", "10.0.0.0/16", 51871, 51871),

				mockCreateSecurityGroupRule("sg-node", "Inbound", "tcp", "10.0.0.0/16", 30000, 32767),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "0.0.0.0/0", -1, -1),
				mockCreateSecurityGroupRule("sg-node", "Outbound", "-1", "10.0.0.0/16", -1, -1),

				mockGetRouteTablesFromNet("vpc-foo", nil),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Public subnet for test-cluster-api/eu-west-2a", "rtb-public"),
				mockLinkRouteTable("rtb-public", "subnet-public"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Controlplane subnet for test-cluster-api/eu-west-2a", "rtb-kcp"),
				mockLinkRouteTable("rtb-kcp", "subnet-kcp"),
				mockCreateRouteTable("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", "Worker subnet for test-cluster-api/eu-west-2a", "rtb-kw"),
				mockLinkRouteTable("rtb-kw", "subnet-kw"),

				mockGetAccountID("account-peer", "ak_peer"),
				mockListNetPeerings("vpc-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockCreateNetPeering("vpc-foo", "vpc-peer", new("account-peer"), "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockAcceptNetPeering(),
				mockGetNetPeering("active"),
				mockGetRouteTablesFromNet("vpc-peer", []osc.RouteTable{
					{RouteTableId: "rtb-peer", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
				}),
				mockGetAccountID("account-peer", "ak_peer"),
				mockCreateRoute("rtb-peer", "10.0.0.0/16", "np-foo", "netPeering"),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockCreateRoute("rtb-public", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kcp", "10.1.0.0/16", "np-foo", "netPeering"),
				mockCreateRoute("rtb-kw", "10.1.0.0/16", "np-foo", "netPeering"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}}},
					{RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}}},
					{RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}}},
				}),
				mockGetNetAccessPoint("vpc-foo", "api", nil),
				mockCreateNetAccessPoint("vpc-foo", "api", "9e1db9c4-bf0a-4583-8999-203ec002c520", []string{"rtb-kw", "rtb-kcp"}),

				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockCreateLoadBalancer("test-cluster-api-k8s", "internet-facing", "subnet-public", "sg-lb"),
				mockConfigureHealthCheck("test-cluster-api-k8s"),
				mockCreateLoadBalancerTag("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runClusterTest(t, tc)
		})
	}
}

func TestReconcileOSCCluster_Update(t *testing.T) {
	// disable random reconciliation of security groups
	scope.Rand = func() int { return 100 }

	tcs := []testcase{
		{
			name:            "[v1beta1] reconciliation on a reconciled cluster does nothing",
			clusterSpec:     "v1beta1/ready",
			clusterBaseSpec: "base",
		},
		{
			name:            "[v1beta2] reconciliation on a reconciled cluster does nothing",
			clusterSpec:     "v1beta2/ready",
			clusterBaseSpec: "base",
		},
		{
			name:            "[v1beta1] a migrated cluster with manual net wil not need retracking",
			clusterSpec:     "v1beta1/ready-net",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchIncrementClusterGeneration(),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),
				mockSubnetFound("subnet-public"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-kcp"),
				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockNatServiceFound("nat-foo"),

				mockGetSecurityGroup("sg-kw", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24", "10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-kcp", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-lb", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-node", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),

				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"subnet-public/nat": "ipalloc-nat",
					},
				}),
			},
		},
		{
			name:            "[v1beta1] a migrated cluster with automatic net will need retracking",
			clusterSpec:     "v1beta1/ready",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchIncrementClusterGeneration(),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),
				mockSubnetFound("subnet-public"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-kcp"),
				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockGetNatServiceFromSubnet("subnet-public", &osc.NatService{
					NatServiceId: "nat-foo",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
				}),

				mockGetSecurityGroup("sg-kw", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24", "10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-kcp", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-lb", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-node", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),

				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertHasClusterFinalizer(),
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"subnet-public/nat": "ipalloc-nat",
					},
				}),
			},
		},
		{
			name:            "[v1beta2] A rule may be added to a cluster (automatic config)",
			clusterSpec:     "v1beta2/ready",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchAdditionalSGRule(infrastructurev1beta2.OscAdditionalSecurityRules{
					Roles: []infrastructurev1beta2.OscRole{infrastructurev1beta2.RoleWorker},
					Rules: []infrastructurev1beta2.OscSecurityGroupRule{{
						Flow:     "Inbound",
						Ports:    []infrastructurev1beta2.Port{"tcp/24-25"},
						IpRanges: []string{"1.2.3.4/32", "4.5.6.7/32"},
					}},
				}),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),
				mockSubnetFound("subnet-public"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-kcp"),
				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockNatServiceFound("nat-foo"),

				mockGetSecurityGroup("sg-kw", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24", "10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "1.2.3.4/32", 24, 25),
				mockCreateSecurityGroupRule("sg-kw", "Inbound", "tcp", "4.5.6.7/32", 24, 25),
				mockGetSecurityGroup("sg-kcp", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-lb", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-node", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),

				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta2] A rule may be removed from a cluster (automatic config)",
			clusterSpec:     "v1beta2/ready",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchIncrementClusterGeneration(),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),
				mockSubnetFound("subnet-public"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-kcp"),
				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockNatServiceFound("nat-foo"),

				mockGetSecurityGroup("sg-kw", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 33, ToPortRange: 33, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockDeleteSecurityGroupRule("sg-kw", "Inbound", "tcp", "10.0.4.0/24", "", 33, 33),
				mockGetSecurityGroup("sg-kcp", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-lb", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-node", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),

				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta2] A rule with an associated SG (likely CCM created) is not removed from a cluster (automatic config)",
			clusterSpec:     "v1beta2/ready",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchIncrementClusterGeneration(),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),
				mockSubnetFound("subnet-public"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-kcp"),
				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockNatServiceFound("nat-foo"),

				mockGetSecurityGroup("sg-kw", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-kcp", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-lb", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-node", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, SecurityGroupsMembers: []osc.SecurityGroupsMember{{SecurityGroupId: "sg-ccmlb"}}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),

				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
		{
			name:            "[v1beta1] A cluster with a bastion has been moved by clusterctl move, status is updated",
			clusterSpec:     "v1beta1/base-bastion",
			clusterBaseSpec: "base",
			mockFuncs: []mockFunc{
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", []osc.Net{{NetId: "vpc-foo", IpRange: "10.0.0.0/16"}}),
				mockGetSubnetFromNet("vpc-foo", "10.0.4.0/24", &osc.Subnet{SubnetId: "subnet-kcp"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.3.0/24", &osc.Subnet{SubnetId: "subnet-kw"}),
				mockGetSubnetFromNet("vpc-foo", "10.0.2.0/24", &osc.Subnet{SubnetId: "subnet-public"}),
				mockInternetServiceForNetFound("vpc-foo", "igw-foo"),

				mockGetSecurityGroupFromName("test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 22, ToPortRange: 22, IpRanges: []string{"10.0.2.0/24"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),
				mockGetSecurityGroupFromName("test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.SecurityGroup{
					SecurityGroupId: "sg-bastion",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 22, ToPortRange: 22, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 22, ToPortRange: 22, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),
				mockGetNatServiceFromSubnet("subnet-public", &osc.NatService{
					NatServiceId: "nat-foo",
					PublicIps:    []osc.PublicIpLight{{PublicIpId: "ipalloc-nat"}},
				}),
				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),

				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),

				mockGetVmFromClientToken("bastion-9e1db9c4-bf0a-4583-8999-203ec002c520", &osc.Vm{
					VmId:     "i-bastion",
					PublicIp: new("1.2.3.4"),
					State:    osc.VmStateRunning,
				}),
				mockGetPublicIpByIp("1.2.3.4", "ipalloc-bastion"),
			},
			clusterAsserts: []assertOSCClusterFunc{
				assertStatusClusterResources(infrastructurev1beta2.OscClusterResources{
					Net: map[string]string{
						"10.0.0.0/16": "vpc-foo",
					},
					Subnet: map[string]string{
						"10.0.2.0/24": "subnet-public",
						"10.0.3.0/24": "subnet-kw",
						"10.0.4.0/24": "subnet-kcp",
					},
					InternetService: map[string]string{
						"10.0.0.0/16": "igw-foo",
					},
					SecurityGroup: map[string]string{
						"test-cluster-api-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520": "sg-kcp",
						"test-cluster-api-worker-9e1db9c4-bf0a-4583-8999-203ec002c520":       "sg-kw",
						"test-cluster-api-lb-9e1db9c4-bf0a-4583-8999-203ec002c520":           "sg-lb",
						"test-cluster-api-node-9e1db9c4-bf0a-4583-8999-203ec002c520":         "sg-node",
						"test-cluster-api-bastion-9e1db9c4-bf0a-4583-8999-203ec002c520":      "sg-bastion",
					},
					NatService: map[string]string{
						"subnet-public": "nat-foo",
					},
					PublicIPs: map[string]string{
						"bastion":           "ipalloc-bastion",
						"subnet-public/nat": "ipalloc-nat",
					},
					Bastion: map[string]string{
						"default": "i-bastion",
					},
				}),
			},
		},
		{
			name:            "[v1beta2] A NAT service has been deleted, it is recreated with the associated routes",
			clusterSpec:     "v1beta2/ready",
			clusterBaseSpec: "base",
			clusterPatches: []patchOSCClusterFunc{
				patchIncrementClusterGeneration(),
			},
			mockFuncs: []mockFunc{
				mockNetFound("vpc-foo"),
				mockSubnetFound("subnet-public"),
				mockSubnetFound("subnet-kw"),
				mockSubnetFound("subnet-kcp"),
				mockInternetServiceFound("vpc-foo", "igw-foo"),

				mockGetSecurityGroup("sg-kw", &osc.SecurityGroup{
					SecurityGroupId: "sg-kw",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.3.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10250, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 443, ToPortRange: 443, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 1024, ToPortRange: 65535, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-kcp", &osc.SecurityGroup{
					SecurityGroupId: "sg-kcp",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 10250, ToPortRange: 10252, IpRanges: []string{"10.0.4.0/24"}},
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 2378, ToPortRange: 2380, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-lb", &osc.SecurityGroup{
					SecurityGroupId: "sg-lb",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"0.0.0.0/0"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "tcp", FromPortRange: 6443, ToPortRange: 6443, IpRanges: []string{"10.0.4.0/24"}},
					},
				}),
				mockGetSecurityGroup("sg-node", &osc.SecurityGroup{
					SecurityGroupId: "sg-node",
					InboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "icmp", FromPortRange: 8, ToPortRange: 8, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 179, ToPortRange: 179, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 4789, ToPortRange: 4789, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 5473, ToPortRange: 5473, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51820, ToPortRange: 51821, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "4", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8285, ToPortRange: 8285, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 8472, ToPortRange: 8472, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4240, ToPortRange: 4240, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 4244, ToPortRange: 4244, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "udp", FromPortRange: 51871, ToPortRange: 51871, IpRanges: []string{"10.0.0.0/16"}},
						{IpProtocol: "tcp", FromPortRange: 30000, ToPortRange: 32767, IpRanges: []string{"10.0.0.0/16"}},
					},
					OutboundRules: []osc.SecurityGroupRule{
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"0.0.0.0/0"}},
						{IpProtocol: "-1", FromPortRange: -1, ToPortRange: -1, IpRanges: []string{"10.0.0.0/16"}},
					},
				}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("nat-foo")}},
					},
				}),
				mockNatServiceNotFound("nat-foo"),
				mockPublicIpFound("ipalloc-nat", &osc.PublicIp{PublicIp: "1.2.3.4"}),
				mockCreateNatService("ipalloc-nat", "subnet-public", "Nat service for test-cluster-api/eu-west-2a", "9e1db9c4-bf0a-4583-8999-203ec002c520", "nat-bar"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{
						RouteTableId: "rtb-public", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-public"}},
						Routes: []osc.Route{{DestinationIpRange: "0.0.0.0/0", GatewayId: new("igw-foo")}},
					},
					{
						RouteTableId: "rtb-kcp", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kcp"}},
						Routes: []osc.Route{},
					},
					{
						RouteTableId: "rtb-kw", LinkRouteTables: []osc.LinkRouteTable{{SubnetId: "subnet-kw"}},
						Routes: []osc.Route{},
					},
				}),
				mockCreateRoute("rtb-kcp", "0.0.0.0/0", "nat-bar", "nat"),
				mockCreateRoute("rtb-kw", "0.0.0.0/0", "nat-bar", "nat"),

				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runClusterTest(t, tc)
		})
	}
}

func TestReconcileOSCCluster_Delete(t *testing.T) {
	tcs := []testcase{
		{
			name:           "[v1beta1] Deleting a cluster",
			clusterSpec:    "v1beta1/ready",
			clusterPatches: []patchOSCClusterFunc{patchDeleteCluster()},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat"),
				mockDeletePublicIp("ipalloc-nat"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3", SubnetId: "subnet-1555ea91"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37", SubnetId: "subnet-c1a282b0"}}},
					{RouteTableId: "rtb-eeacfe8a", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-90bda9c8", SubnetId: "subnet-174f5ec4"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),
				mockUnlinkRouteTable("rtbassoc-90bda9c8"),
				mockDeleteRouteTable("rtb-eeacfe8a"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{}, {}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
					{
						SecurityGroupId: "sg-750ae810", InboundRules: []osc.SecurityGroupRule{{}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
				}),
				mockDeleteSecurityGroup("sg-a093d014", nil),
				mockDeleteSecurityGroup("sg-750ae810", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),
			},
			assertDeleted: true,
		},
		{
			name:           "[v1beta2] Deleting a cluster",
			clusterSpec:    "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{patchDeleteCluster()},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
					SubnetId: "subnet-public",
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat"),
				mockDeletePublicIp("ipalloc-nat"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3", SubnetId: "subnet-1555ea91"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37", SubnetId: "subnet-c1a282b0"}}},
					{RouteTableId: "rtb-eeacfe8a", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-90bda9c8", SubnetId: "subnet-174f5ec4"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),
				mockUnlinkRouteTable("rtbassoc-90bda9c8"),
				mockDeleteRouteTable("rtb-eeacfe8a"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{}, {}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
					{
						SecurityGroupId: "sg-750ae810", InboundRules: []osc.SecurityGroupRule{{}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
				}),
				mockDeleteSecurityGroup("sg-a093d014", nil),
				mockDeleteSecurityGroup("sg-750ae810", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] Deleting a cluster with a keypair",
			clusterSpec: "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{
				patchDeleteCluster(),
				patchCreateKeypair(infrastructurev1beta2.OscKeypair{
					Name: "keypair",
				}),
			},
			kubeObjects: []client.Object{
				&corev1.Secret{
					Name: "test-cluster-api-keypair", Namespace: "cluster-api-test",
					Immutable: new(true),
					Type:      corev1.SecretTypeSSHAuth,
					Data: map[string][]byte{
						corev1.SSHAuthPrivateKey: []byte("privatekey"),
					},
				},
			},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
					SubnetId: "subnet-public",
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat"),
				mockDeletePublicIp("ipalloc-nat"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3", SubnetId: "subnet-1555ea91"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37", SubnetId: "subnet-c1a282b0"}}},
					{RouteTableId: "rtb-eeacfe8a", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-90bda9c8", SubnetId: "subnet-174f5ec4"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),
				mockUnlinkRouteTable("rtbassoc-90bda9c8"),
				mockDeleteRouteTable("rtb-eeacfe8a"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{}, {}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
					{
						SecurityGroupId: "sg-750ae810", InboundRules: []osc.SecurityGroupRule{{}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
				}),
				mockDeleteSecurityGroup("sg-a093d014", nil),
				mockDeleteSecurityGroup("sg-750ae810", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),

				mockKeypairFound("keypair", &osc.Keypair{}),
				mockDeleteKeypair("keypair"),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] Deleting a cluster with a keypair, the keypair has already been deleted",
			clusterSpec: "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{
				patchDeleteCluster(),
				patchCreateKeypair(infrastructurev1beta2.OscKeypair{
					Name: "keypair",
				}),
			},
			kubeObjects: []client.Object{
				&corev1.Secret{
					Name: "test-cluster-api-keypair", Namespace: "cluster-api-test",
					Immutable: new(true),
					Type:      corev1.SecretTypeSSHAuth,
					Data: map[string][]byte{
						corev1.SSHAuthPrivateKey: []byte("privatekey"),
					},
				},
			},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
					SubnetId: "subnet-public",
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat"),
				mockDeletePublicIp("ipalloc-nat"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3", SubnetId: "subnet-1555ea91"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37", SubnetId: "subnet-c1a282b0"}}},
					{RouteTableId: "rtb-eeacfe8a", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-90bda9c8", SubnetId: "subnet-174f5ec4"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),
				mockUnlinkRouteTable("rtbassoc-90bda9c8"),
				mockDeleteRouteTable("rtb-eeacfe8a"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{}, {}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
					{
						SecurityGroupId: "sg-750ae810", InboundRules: []osc.SecurityGroupRule{{}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
				}),
				mockDeleteSecurityGroup("sg-a093d014", nil),
				mockDeleteSecurityGroup("sg-750ae810", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),

				mockNoKeypairFound("keypair"),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] Deleting a cluster without deleting a keypair that needs to be kept",
			clusterSpec: "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{
				patchDeleteCluster(),
				patchCreateKeypair(infrastructurev1beta2.OscKeypair{
					Name:              "keypair",
					KeepAfterDeletion: true,
				}),
			},
			kubeObjects: []client.Object{
				&corev1.Secret{
					Name: "test-cluster-api-keypair", Namespace: "cluster-api-test",
					Immutable: new(true),
					Type:      corev1.SecretTypeSSHAuth,
					Data: map[string][]byte{
						corev1.SSHAuthPrivateKey: []byte("privatekey"),
					},
				},
			},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
					SubnetId: "subnet-public",
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat"),
				mockDeletePublicIp("ipalloc-nat"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3", SubnetId: "subnet-1555ea91"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37", SubnetId: "subnet-c1a282b0"}}},
					{RouteTableId: "rtb-eeacfe8a", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-90bda9c8", SubnetId: "subnet-174f5ec4"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),
				mockUnlinkRouteTable("rtbassoc-90bda9c8"),
				mockDeleteRouteTable("rtb-eeacfe8a"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{}, {}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
					{
						SecurityGroupId: "sg-750ae810", InboundRules: []osc.SecurityGroupRule{{}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
				}),
				mockDeleteSecurityGroup("sg-a093d014", nil),
				mockDeleteSecurityGroup("sg-750ae810", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),
			},
			assertDeleted: true,
		},
		{
			name:           "[v1beta2] A NAT public IP is not deleted if properly tagged",
			clusterSpec:    "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{patchDeleteCluster()},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
					SubnetId: "subnet-public",
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat", &osc.PublicIp{PublicIpId: "ipalloc-nat", Tags: []osc.ResourceTag{{Key: net.NoDeleteTag}}}),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3", SubnetId: "subnet-1555ea91"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37", SubnetId: "subnet-c1a282b0"}}},
					{RouteTableId: "rtb-eeacfe8a", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-90bda9c8", SubnetId: "subnet-174f5ec4"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),
				mockUnlinkRouteTable("rtbassoc-90bda9c8"),
				mockDeleteRouteTable("rtb-eeacfe8a"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{}, {}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
					{
						SecurityGroupId: "sg-750ae810", InboundRules: []osc.SecurityGroupRule{{}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
				}),
				mockDeleteSecurityGroup("sg-a093d014", nil),
				mockDeleteSecurityGroup("sg-750ae810", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),
			},
			assertDeleted: true,
		},
		{
			name:           "[v1beta2] Cluster is deleted even if no resource have been created",
			clusterSpec:    "v1beta2/base",
			clusterPatches: []patchOSCClusterFunc{patchDeleteCluster()},
			mockFuncs: []mockFunc{
				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
			},
			assertDeleted: true,
		},
		{
			name:            "[v1beta2] An airgapped cluster is deleted even if no resource have been created",
			clusterSpec:     "v1beta2/airgap",
			clusterBaseSpec: "base",
			clusterPatches:  []patchOSCClusterFunc{patchDeleteCluster()},
			mockFuncs: []mockFunc{
				mockGetLoadBalancer("test-cluster-api-k8s", nil),
				mockListNets("9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockGetNet("vpc-mgmt", &osc.Net{IpRange: "10.1.0.0/16"}),
			},
			assertDeleted: true,
		},
		{
			name:           "[v1beta2] If LB is already deleted, continue with the rest",
			clusterSpec:    "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{patchDeleteCluster()},
			mockFuncs: []mockFunc{
				mockGetLoadBalancer("test-cluster-api-k8s", nil),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
					SubnetId: "subnet-public",
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat"),
				mockDeletePublicIp("ipalloc-nat"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{}, {}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
					{
						SecurityGroupId: "sg-750ae810", InboundRules: []osc.SecurityGroupRule{{}}, OutboundRules: []osc.SecurityGroupRule{{}},
					},
				}),
				mockDeleteSecurityGroup("sg-a093d014", nil),
				mockDeleteSecurityGroup("sg-750ae810", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),
			},
			assertDeleted: true,
		},
		{
			name:           "[v1beta2] Delete securityGroupRules with securityGroups before deleting securityGroups",
			clusterSpec:    "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{patchDeleteCluster()},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),

				mockListNatServices("vpc-foo", []osc.NatService{{
					NatServiceId: "nat-223a4dd4",
					PublicIps: []osc.PublicIpLight{{
						PublicIpId: "ipalloc-nat",
					}},
					SubnetId: "subnet-public",
				}}),
				mockDeleteNatService("nat-223a4dd4"),
				mockPublicIpFound("ipalloc-nat"),
				mockDeletePublicIp("ipalloc-nat"),

				mockGetRouteTablesFromNet("vpc-foo", []osc.RouteTable{
					{RouteTableId: "rtb-0a4640a6", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-643430b3"}}},
					{RouteTableId: "rtb-194c971e", LinkRouteTables: []osc.LinkRouteTable{{LinkRouteTableId: "rtbassoc-09475c37"}}},
				}),
				mockUnlinkRouteTable("rtbassoc-643430b3"),
				mockDeleteRouteTable("rtb-0a4640a6"),
				mockUnlinkRouteTable("rtbassoc-09475c37"),
				mockDeleteRouteTable("rtb-194c971e"),

				mockGetSecurityGroupsFromNet("vpc-foo", []osc.SecurityGroup{
					{
						SecurityGroupId: "sg-a093d014", InboundRules: []osc.SecurityGroupRule{{
							FromPortRange: 33, ToPortRange: 34, IpProtocol: "tcp", SecurityGroupsMembers: []osc.SecurityGroupsMember{{SecurityGroupId: "sg-foo"}, {SecurityGroupId: "sg-bar"}},
						}}, OutboundRules: []osc.SecurityGroupRule{{
							FromPortRange: 35, ToPortRange: 36, IpProtocol: "tcp", SecurityGroupsMembers: []osc.SecurityGroupsMember{{SecurityGroupId: "sg-foo"}, {SecurityGroupId: "sg-bar"}},
						}},
					},
				}),
				mockDeleteSecurityGroupRule("sg-a093d014", "Inbound", "tcp", "", "sg-foo", 33, 34),
				mockDeleteSecurityGroupRule("sg-a093d014", "Inbound", "tcp", "", "sg-bar", 33, 34),
				mockDeleteSecurityGroupRule("sg-a093d014", "Outbound", "tcp", "", "sg-foo", 35, 36),
				mockDeleteSecurityGroupRule("sg-a093d014", "Outbound", "tcp", "", "sg-bar", 35, 36),
				mockDeleteSecurityGroup("sg-a093d014", nil),

				mockInternetServiceFound("vpc-foo", "igw-foo"),
				mockUnlinkInternetService("igw-foo", "vpc-foo"),
				mockDeleteInternetService("igw-foo"),

				mockListNetAccessPoints("vpc-foo", nil),

				mockSubnetFound("subnet-public"),
				mockDeleteSubnet("subnet-public"),
				mockSubnetFound("subnet-kcp"),
				mockDeleteSubnet("subnet-kcp"),
				mockSubnetFound("subnet-kw"),
				mockDeleteSubnet("subnet-kw"),
				mockNetFound("vpc-foo"),
				mockDeleteNet("vpc-foo"),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] Deleting a cluster based on an existing network/security groups",
			clusterSpec: "v1beta2/ready",
			clusterPatches: []patchOSCClusterFunc{
				patchDeleteCluster(),
				patchUseExistingNet(),
				patchUseExistingSecurityGroups(),
			},
			mockFuncs: []mockFunc{
				mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-k8s-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockDeleteLoadBalancer("test-cluster-api-k8s"),
			},
			assertDeleted: true,
		},
		{
			name:            "[v1beta2] trying to delete a cluster without owner",
			clusterSpec:     "v1beta2/ready",
			clusterBaseSpec: "-",
			clusterPatches: []patchOSCClusterFunc{
				patchDeleteCluster(),
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runClusterTest(t, tc)
		})
	}
}
