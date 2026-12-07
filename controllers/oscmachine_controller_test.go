/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package controllers_test

import (
	"context"
	"testing"

	infrastructurev1beta1 "github.com/outscale/cluster-api-provider-outscale/api/v1beta1"
	infrastructurev1beta2 "github.com/outscale/cluster-api-provider-outscale/api/v1beta2"
	"github.com/outscale/cluster-api-provider-outscale/cloud/services/compute"
	"github.com/outscale/cluster-api-provider-outscale/cloud/services/net"
	"github.com/outscale/cluster-api-provider-outscale/cloud/services/tag"
	"github.com/outscale/cluster-api-provider-outscale/controllers"
	"github.com/outscale/osc-sdk-go/services/osc/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func runMachineTest(t *testing.T, tc testcase) {
	c, oc := loadClusterSpecs(t, tc.clusterSpec, tc.clusterBaseSpec)
	m, om := loadMachineSpecs(t, tc.machineSpec, tc.machineBaseSpec, oc.Name)
	for _, fn := range tc.machinePatches {
		fn(om)
	}
	om.Spec.Vm.SetDefaultValue()
	fakeScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(fakeScheme)
	_ = clusterv1.AddToScheme(fakeScheme)
	_ = apiextensionsv1.AddToScheme(fakeScheme)
	_ = infrastructurev1beta1.AddToScheme(fakeScheme)
	_ = infrastructurev1beta2.AddToScheme(fakeScheme)
	client := fake.NewClientBuilder().WithScheme(fakeScheme).
		WithStatusSubresource(om).WithObjects(c, oc, m, om).Build()
	mockCtrl := gomock.NewController(t)
	region := tc.region
	if region == "" {
		region = "eu-west-2"
	}
	cs := newMockCloudServices(mockCtrl, region)
	rec := controllers.OscMachineReconciler{
		Client:   client,
		Recorder: record.NewFakeRecorder(100),
		Tracker: &controllers.MachineResourceTracker{
			Cloud: cs,
		},
		ClusterTracker: &controllers.ClusterResourceTracker{
			Cloud: cs,
		},
		AZAllocator: controllers.NewMultiAZAllocator(client),
		Cloud:       cs,
	}
	nsn := types.NamespacedName{
		Namespace: om.Namespace,
		Name:      om.Name,
	}
	step := &tc
	for step != nil {
		for _, fn := range step.mockFuncs {
			fn(cs)
		}
		res, err := rec.Reconcile(context.TODO(), controllerruntime.Request{NamespacedName: nsn})
		if step.hasError {
			require.Error(t, err)
			assert.Zero(t, res)
		} else {
			require.NoError(t, err)
			assert.Equal(t, step.requeue, res.RequeueAfter > 0 || res.Requeue, "requeued")
		}
		var out infrastructurev1beta2.OscMachine
		err = client.Get(context.TODO(), nsn, &out)
		switch {
		case step.assertDeleted:
			require.True(t, apierrors.IsNotFound(err), "resource must have been deleted")
		default:
			require.NoError(t, err, "resource was not found")
			for _, fn := range step.machineAsserts {
				fn(t, &out)
			}
		}
		step = step.next
	}
}

func TestReconcileOSCMachine_Create(t *testing.T) {
	tcs := []testcase{
		// Worker node, with 3 reconciliation loops
		{
			name:        "[v1beta2] Creating a worker with base parameters, vm is pending",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockGetSubnet("subnet-kw", &osc.Subnet{SubnetId: "subnet-kw", NetId: "vpc-foo", SubregionName: "eu-west-2a"}),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseServerTag: "test-cluster-api-md-0",
				}),
			},
			requeue: true,
			machineAsserts: []assertOSCMachineFunc{
				assertHasMachineFinalizer(),
				assertVmExists("i-foo", osc.VmStatePending, false),
				assertAnnotations(map[string]string{
					"topology.outscale.com/net":       "vpc-foo",
					"topology.outscale.com/subnet":    "subnet-kw",
					"topology.outscale.com/subregion": "eu-west-2a",
					"topology.outscale.com/netrange":  "10.0.0.0/16",
				}),
			},
			next: &testcase{
				name:        "[v1beta2] worker has been created, but vm is still pending",
				clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
				machinePatches: []patchOSCMachineFunc{patchVmExists("i-foo", osc.VmStatePending, false)},
				mockFuncs: []mockFunc{
					mockGetVm("i-foo", "pending", false),
				},
				requeue:        true,
				machineAsserts: []assertOSCMachineFunc{assertVmExists("i-foo", osc.VmStatePending, false)},
				next: &testcase{
					name:        "[v1beta2] worker has been created, and vm is now running",
					clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
					machinePatches: []patchOSCMachineFunc{patchVmExists("i-foo", osc.VmStatePending, false)},
					mockFuncs: []mockFunc{
						mockGetVm("i-foo", "running", false),
						mockVmSetCCMTag("i-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
					},
					machineAsserts: []assertOSCMachineFunc{
						assertVmExists("i-foo", osc.VmStateRunning, true),
						assertVolumesAreConfigured(),
					},
				},
			},
		},
		{
			name:        "[v1beta2] Using an opensource image (eu-west-2)",
			region:      "eu-west-2",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchUseOpenSourceOMI(),
			},
			mockFuncs: []mockFunc{
				mockOpenSourceImageFound("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "eu-west-2", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseServerTag: "test-cluster-api-md-0",
				}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] Using an opensource image (us-east-2)",
			region:      "us-east-2",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchUseOpenSourceOMI(),
			},
			mockFuncs: []mockFunc{
				mockOpenSourceImageFound("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "us-east-2", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseServerTag: "test-cluster-api-md-0",
				}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] Using an opensource image (cloudgouv-eu-west-1)",
			region:      "cloudgouv-eu-west-1",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchUseOpenSourceOMI(),
			},
			mockFuncs: []mockFunc{
				mockOpenSourceImageFound("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "cloudgouv-eu-west-1", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseServerTag: "test-cluster-api-md-0",
				}),
			},
			requeue: true,
		},

		// Control plane node
		{
			name:        "[v1beta2] Creating a controlplane with base parameters, vm is running & LB is ok",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-controlplane",
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("uster-api-test-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kcp"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kcp", []string{"sg-kcp", "sg-node"}, []string{}, "cluster-api-test-controlplane", "uster-api-test-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{}),
			},
			machineAsserts: []assertOSCMachineFunc{
				assertHasMachineFinalizer(),
				assertVmExists("i-foo", osc.VmStatePending, false),
			},
			requeue: true,
			next: &testcase{
				mockFuncs: []mockFunc{
					mockGetVm("i-foo", "running", false),
					mockLoadBalancerFound("test-cluster-api-k8s", "test-cluster-api-9e1db9c4-bf0a-4583-8999-203ec002c520"),
					mockLinkLoadBalancer("i-foo", "test-cluster-api-k8s"),
					mockVmSetCCMTag("i-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				},
				machineAsserts: []assertOSCMachineFunc{
					assertHasMachineFinalizer(),
					assertVmExists("i-foo", osc.VmStateRunning, true),
				},
			},
		},
		{
			name:        "[v1beta2] Creating a controlplane with base parameters, vm is running & LB is not found",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-controlplane",
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("uster-api-test-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kcp"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kcp", []string{"sg-kcp", "sg-node"}, []string{}, "cluster-api-test-controlplane", "uster-api-test-controlplane-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{}),
			},
			requeue: true,
			machineAsserts: []assertOSCMachineFunc{
				assertHasMachineFinalizer(),
				assertVmExists("i-foo", osc.VmStatePending, false),
			},
			next: &testcase{
				mockFuncs: []mockFunc{
					mockGetVm("i-foo", "running", false),
					mockGetLoadBalancer("test-cluster-api-k8s", nil),
				},
				hasError: true,
			},
		},

		// Volumes
		{
			name:        "[v1beta2] Creating a vm with additional volumes",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker-volumes",
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmWithVolumes("i-foo", []infrastructurev1beta2.OscVolume{{
					Description: "root",
					Root:        true,
					Size:        15,
					Type:        infrastructurev1beta2.OscVolumeType(osc.VolumeTypeGp2),
				}, {
					Description: "data",
					Size:        15,
					Type:        infrastructurev1beta2.OscVolumeType(osc.VolumeTypeIo1),
					Iops:        500,
					Device:      "/dev/sdb",
				}, {
					Description:  "images",
					Size:         15,
					Type:         infrastructurev1beta2.OscVolumeType(osc.VolumeTypeGp2),
					Device:       "/dev/sdc",
					FromSnapshot: "snap-foo",
				}}, "vo-foo", "vol-bar", "vol-baz"),
			},
			requeue: true,
			machineAsserts: []assertOSCMachineFunc{
				assertHasMachineFinalizer(),
				assertVmExists("i-foo", osc.VmStatePending, false),
			},
			next: &testcase{
				mockFuncs: []mockFunc{
					mockGetVm("i-foo", "running", false),
					mockVmSetCCMTag("i-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				},
				machineAsserts: []assertOSCMachineFunc{
					assertHasMachineFinalizer(),
					assertVmExists("i-foo", osc.VmStateRunning, true),
					assertVolumesAreConfigured("/dev/sdb", "vol-bar", "/dev/sdc", "vol-baz"),
				},
			},
		},

		// Public IPs
		{
			name:        "[v1beta2] Creating a vm with a dynamic public IP",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchUsePublicIP(),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreatePublicIp("cluster-api-test-worker", "9e1db9c4-bf0a-4583-8999-203ec002c520", "ipalloc-worker", "1.2.3.4"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.AutoAttachExternalIPTag: "1.2.3.4",
					compute.RepulseServerTag:        "test-cluster-api-md-0",
				}),
			},
			requeue: true,
			machineAsserts: []assertOSCMachineFunc{
				assertHasMachineFinalizer(),
				assertVmExists("i-foo", osc.VmStatePending, false),
			},
			next: &testcase{
				mockFuncs: []mockFunc{
					mockGetVm("i-foo", "running", false),
					mockVmSetCCMTag("i-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				},
				machineAsserts: []assertOSCMachineFunc{
					assertHasMachineFinalizer(),
					assertVmExists("i-foo", osc.VmStateRunning, true),
					assertStatusMachineResources(infrastructurev1beta2.OscMachineResources{
						Image: map[string]string{
							"default": "ami-foo",
						},
						PublicIPs: map[string]string{
							"default": "ipalloc-worker",
						},
						Volumes: map[string]string{
							"/dev/sda1": "vol-foo",
						},
					}),
				},
			},
		},
		{
			name:        "[v1beta2] Creating a vm with a public IP from a pool",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchUsePublicIP("pool-foo"),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockListPublicIpsFromPool("pool-foo", []osc.PublicIp{{PublicIpId: "ipalloc-foo", PublicIp: "1.2.3.4"}}),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.AutoAttachExternalIPTag: "1.2.3.4",
					compute.RepulseServerTag:        "test-cluster-api-md-0",
				}),
			},
			requeue: true,
			machineAsserts: []assertOSCMachineFunc{
				assertHasMachineFinalizer(),
				assertVmExists("i-foo", osc.VmStatePending, false),
			},
			next: &testcase{
				mockFuncs: []mockFunc{
					mockGetVm("i-foo", "running", false),
					mockVmSetCCMTag("i-foo", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
				},
				machineAsserts: []assertOSCMachineFunc{
					assertHasMachineFinalizer(),
					assertVmExists("i-foo", osc.VmStateRunning, true),
					assertStatusMachineResources(infrastructurev1beta2.OscMachineResources{
						Image: map[string]string{
							"default": "ami-foo",
						},
						PublicIPs: map[string]string{
							"default": "ipalloc-foo",
						},
						Volumes: map[string]string{
							"/dev/sda1": "vol-foo",
						},
					}),
				},
			},
		},
		{
			name:        "[v1beta2] When the IP pool is empty, an error is returned",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchUsePublicIP("pool-foo"),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockListPublicIpsFromPool("pool-foo", []osc.PublicIp{}),
			},
			hasError: true,
		},
		{
			name:        "[v1beta2] When the IP pool is fully used, an error is returned",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchUsePublicIP("pool-foo"),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockListPublicIpsFromPool("pool-foo", []osc.PublicIp{{LinkPublicIpId: new("ipassoc-foo"), PublicIp: "1.2.3.4"}}),
			},
			hasError: true,
		},

		// repulse
		{
			name:        "[v1beta2] The default server repulse can be disabled",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchRepulse(infrastructurev1beta2.OscPlacement{RepulseServer: new("")}),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] A server repulse can be configured",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchRepulse(infrastructurev1beta2.OscPlacement{RepulseServer: new("foo")}),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseServerTag: "foo",
				}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] A strict server repulse can be configured",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchRepulse(infrastructurev1beta2.OscPlacement{RepulseServer: new("foo"), ServerStrict: true}),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseServerStrictTag: "foo",
				}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] A cluster repulse can be configured",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchRepulse(infrastructurev1beta2.OscPlacement{RepulseCluster: "foo"}),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseClusterTag: "foo",
				}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] A strict cluster repulse can be configured",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchRepulse(infrastructurev1beta2.OscPlacement{RepulseCluster: "foo", ClusterStrict: true}),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseClusterStrictTag: "foo",
				}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] Both repulse can be configured",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchRepulse(infrastructurev1beta2.OscPlacement{RepulseServer: new("foo"), RepulseCluster: "bar", ClusterStrict: true}),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseServerTag:        "foo",
					compute.RepulseClusterStrictTag: "bar",
				}),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] Repulse is ignored if repulse tags are configured",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/base-worker",
			machinePatches: []patchOSCMachineFunc{
				patchTags(map[string]string{
					compute.RepulseClusterStrictTag: "bar",
				}),
			},
			mockFuncs: []mockFunc{
				mockImageFoundByName("ubuntu-2204-kubernetes-v1.32.13-2026-03-06", "01234", "ami-foo"),
				mockGetVmFromClientToken("cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", nil),
				mockReadTagByNameNoneFound(tag.VmResourceType, "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520"),
				mockSubnetFound("subnet-kw"),
				mockCreateVmNoVolumes("i-foo", "ami-foo", "subnet-kw", []string{"sg-kw", "sg-node"}, []string{}, "cluster-api-test-worker", "cluster-api-test-worker-9e1db9c4-bf0a-4583-8999-203ec002c520", map[string]string{
					compute.RepulseClusterStrictTag: "bar",
				}),
			},
			requeue: true,
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runMachineTest(t, tc)
		})
	}
}

func TestReconcileOSCMachine_Update(t *testing.T) {
	tcs := []testcase{
		{
			name:        "[v1beta2] worker has been moved by clusterctl move, status is updated",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "ready-worker",
			machinePatches:  []patchOSCMachineFunc{patchMoveMachine()},
			mockFuncs: []mockFunc{
				mockGetVm("i-046f4bd0", osc.VmStateRunning, true),
				mockCheckVmOK("i-046f4bd0", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			machineAsserts: []assertOSCMachineFunc{
				assertStatusMachineResources(infrastructurev1beta2.OscMachineResources{
					Volumes: map[string]string{
						"/dev/sda1": "vol-foo",
					},
				}),
			},
		},
		{
			name:        "[v1beta2] worker is configured but VM is stopped, machine is started and status is set to not ready",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "ready-worker",
			machinePatches:  []patchOSCMachineFunc{patchIncrementMachineGeneration()},
			mockFuncs: []mockFunc{
				mockGetVm("i-046f4bd0", osc.VmStateStopped, true),
				mockStartVm("i-046f4bd0"),
			},
			machineAsserts: []assertOSCMachineFunc{
				assertVmExists("i-046f4bd0", osc.VmStateStopped, false),
			},
			requeue: true,
		},
		{
			name:        "[v1beta2] worker is not ready, VM has started, reconciliation is run and status is set to ready",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "ready-worker",
			machinePatches:  []patchOSCMachineFunc{patchMachineStatus(osc.VmStateStopped, false)},
			mockFuncs: []mockFunc{
				mockGetVm("i-046f4bd0", osc.VmStateRunning, true),
				mockCheckVmOK("i-046f4bd0", "9e1db9c4-bf0a-4583-8999-203ec002c520"),
			},
			machineAsserts: []assertOSCMachineFunc{
				assertVmExists("i-046f4bd0", osc.VmStateRunning, true),
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runMachineTest(t, tc)
		})
	}
}

func TestReconcileOSCMachine_Delete(t *testing.T) {
	tcs := []testcase{
		{
			name:        "[v1beta2] deleting a machine",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "ready-worker",
			machinePatches:  []patchOSCMachineFunc{patchDeleteMachine()},
			mockFuncs: []mockFunc{
				mockGetVm("i-046f4bd0", "running", true),
				mockDeleteVm("i-046f4bd0"),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] deleting a machine with a public ip",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "ready-worker",
			machinePatches: []patchOSCMachineFunc{
				patchDeleteMachine(),
				patchUsePublicIP(),
				patchPublicIPStatus("ipalloc-worker"),
			},
			mockFuncs: []mockFunc{
				mockGetVm("i-046f4bd0", "running", true),
				mockDeleteVm("i-046f4bd0"),
				mockPublicIpFound("ipalloc-worker"),
				mockDeletePublicIp("ipalloc-worker"),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] deleting a machine with a public ip from a pool",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "ready-worker",
			machinePatches: []patchOSCMachineFunc{
				patchDeleteMachine(),
				patchUsePublicIP("pool-foo"),
				patchPublicIPStatus("ipalloc-worker"),
			},
			mockFuncs: []mockFunc{
				mockGetVm("i-046f4bd0", "running", true),
				mockDeleteVm("i-046f4bd0"),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] deleting a machine with a no delete public ip",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "ready-worker",
			machinePatches: []patchOSCMachineFunc{
				patchDeleteMachine(),
				patchUsePublicIP(),
				patchPublicIPStatus("ipalloc-worker"),
			},
			mockFuncs: []mockFunc{
				mockGetVm("i-046f4bd0", "running", true),
				mockDeleteVm("i-046f4bd0"),
				mockPublicIpFound("ipalloc-worker", &osc.PublicIp{PublicIpId: "ipalloc-worker", Tags: []osc.ResourceTag{{Key: net.NoDeleteTag}}}),
			},
			assertDeleted: true,
		},
		{
			name:        "[v1beta2] trying to delete a machine without owner",
			clusterSpec: "v1beta2/ready", machineSpec: "v1beta2/ready-worker",
			machineBaseSpec: "-",
			machinePatches: []patchOSCMachineFunc{
				patchDeleteMachine(),
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			runMachineTest(t, tc)
		})
	}
}
