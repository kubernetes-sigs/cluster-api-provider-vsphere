/*
Copyright 2021 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/vmware/govmomi/simulator"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apirecord "k8s.io/client-go/tools/record"
	utilfeature "k8s.io/component-base/featuregate/testing"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta2"
	"sigs.k8s.io/cluster-api-provider-vsphere/feature"
	"sigs.k8s.io/cluster-api-provider-vsphere/internal/test/helpers/vcsim"
	capvcontext "sigs.k8s.io/cluster-api-provider-vsphere/pkg/context"
	"sigs.k8s.io/cluster-api-provider-vsphere/pkg/context/fake"
	"sigs.k8s.io/cluster-api-provider-vsphere/pkg/identity"
	"sigs.k8s.io/cluster-api-provider-vsphere/pkg/services"
	fake_svc "sigs.k8s.io/cluster-api-provider-vsphere/pkg/services/fake"
	"sigs.k8s.io/cluster-api-provider-vsphere/pkg/services/govmomi"
)

func TestReconcileNormal_WaitingForIPAddrAllocation(t *testing.T) {
	var (
		machine *clusterv1.Machine
		cluster *clusterv1.Cluster

		vsphereVM      *infrav1.VSphereVM
		vsphereMachine *infrav1.VSphereMachine
		vsphereCluster *infrav1.VSphereCluster

		initObjs       []client.Object
		ipAddressClaim *ipamv1.IPAddressClaim
	)

	poolAPIGroup := "some.ipam.api.group"

	// initializing a fake server to replace the vSphere endpoint
	model := simulator.VPX()
	model.Host = 0
	simr, err := vcsim.NewBuilder().WithModel(model).Build()
	if err != nil {
		t.Fatalf("unable to create simulator: %s", err)
	}
	defer simr.Destroy()

	create := func(netSpec infrav1.NetworkSpec) func() {
		return func() {
			vsphereCluster = &infrav1.VSphereCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "valid-vsphere-cluster",
					Namespace: "test",
				},
			}

			cluster = &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "valid-cluster",
					Namespace: "test",
				},
				Spec: clusterv1.ClusterSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						Name: vsphereCluster.Name,
					},
				},
				Status: clusterv1.ClusterStatus{
					Initialization: clusterv1.ClusterInitializationStatus{
						InfrastructureProvisioned: new(true),
					},
				},
			}

			machine = &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "foo",
					Namespace: "test",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "valid-cluster",
					},
				},
			}
			initObjs = createMachineOwnerHierarchy(machine)

			vsphereMachine = &infrav1.VSphereMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "foo-vm",
					Namespace: "test",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "valid-cluster",
					},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: "foo"}},
				},
			}

			vsphereVM = &infrav1.VSphereVM{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "foo",
					Namespace: "test",
					Finalizers: []string{
						infrav1.VMFinalizer,
					},
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "valid-cluster",
					},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: infrav1.GroupVersion.String(), Kind: "VSphereMachine", Name: "foo-vm"}},
					// To make sure PatchHelper does not error out
					ResourceVersion: "1234",
				},
				Spec: infrav1.VSphereVMSpec{
					VirtualMachineCloneSpec: infrav1.VirtualMachineCloneSpec{
						Server:     simr.ServerURL().Host,
						Datacenter: "",
						Datastore:  "",
						Network:    netSpec,
					},
				},
				Status: infrav1.VSphereVMStatus{},
			}

			ipAddressClaim = &ipamv1.IPAddressClaim{
				TypeMeta: metav1.TypeMeta{
					Kind: "IPAddressClaim",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "foo-0-0",
					Namespace: "test",
					Finalizers: []string{
						infrav1.IPAddressClaimFinalizer,
					},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: infrav1.GroupVersion.String(), Kind: "VSphereVM", Name: "foo"}},
				},
				Spec: ipamv1.IPAddressClaimSpec{
					PoolRef: ipamv1.IPPoolReference{
						APIGroup: poolAPIGroup,
						Kind:     "IPAMPools",
						Name:     "my-ip-pool",
					},
				},
			}
		}
	}

	setupReconciler := func(vmService services.VirtualMachineService) vmReconciler {
		initObjs = append(initObjs, vsphereVM, vsphereMachine, machine, cluster, vsphereCluster, ipAddressClaim)
		controllerMgrContext := fake.NewControllerManagerContext(initObjs...)
		password, _ := simr.ServerURL().User.Password()
		controllerMgrContext.Password = password
		controllerMgrContext.Username = simr.ServerURL().User.Username()

		return vmReconciler{
			ControllerManagerContext: controllerMgrContext,
			VMService:                vmService,
			clusterCache:             clustercache.NewFakeClusterCache(controllerMgrContext.Client, client.ObjectKeyFromObject(cluster)),
		}
	}

	t.Run("Waiting for static IP allocation", func(t *testing.T) {
		create(infrav1.NetworkSpec{
			Devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1"},
				{NetworkName: "nw-2"},
			},
		})()
		fakeVMSvc := new(fake_svc.VMService)
		fakeVMSvc.On("ReconcileVM", mock.Anything).Return(services.VirtualMachine{
			Name:     vsphereVM.Name,
			BiosUUID: "265104de-1472-547c-b873-6dc7883fb6cb",
			State:    services.VirtualMachineStatePending,
			Network:  nil,
		}, nil)
		r := setupReconciler(fakeVMSvc)
		g := NewWithT(t)
		// First reconcile should add the paused condition
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).NotTo(HaveOccurred())

		vm := &infrav1.VSphereVM{}
		vmKey := util.ObjectKey(vsphereVM)
		g.Expect(r.Client.Get(context.Background(), vmKey, vm)).To(Succeed())

		g.Expect(conditions.Has(vm, infrav1.VSphereVMVirtualMachineProvisionedCondition)).To(BeTrue())
		vmProvisionCondition := conditions.Get(vm, infrav1.VSphereVMVirtualMachineProvisionedCondition)
		g.Expect(vmProvisionCondition.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(vmProvisionCondition.Reason).To(Equal(infrav1.VSphereVMVirtualMachineWaitingForStaticIPAllocationReason))
	})

	t.Run("Waiting for IP addr allocation", func(t *testing.T) {
		create(infrav1.NetworkSpec{
			Devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1", DHCP4: new(true)},
			},
		})()
		fakeVMSvc := new(fake_svc.VMService)
		fakeVMSvc.On("ReconcileVM", mock.Anything).Return(services.VirtualMachine{
			Name:     vsphereVM.Name,
			BiosUUID: "265104de-1472-547c-b873-6dc7883fb6cb",
			State:    services.VirtualMachineStateReady,
			Network: []infrav1.NetworkStatus{{
				Connected:   new(true),
				IPAddrs:     []string{}, // empty array to show waiting for IP address
				MACAddr:     "blah-mac",
				NetworkName: vsphereVM.Spec.Network.Devices[0].NetworkName,
			}},
		}, nil)
		r := setupReconciler(fakeVMSvc)
		g := NewWithT(t)
		// First reconcile should add the paused condition
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).NotTo(HaveOccurred())

		vm := &infrav1.VSphereVM{}
		vmKey := util.ObjectKey(vsphereVM)
		g.Expect(r.Client.Get(context.Background(), vmKey, vm)).To(Succeed())

		g.Expect(conditions.Has(vm, infrav1.VSphereVMVirtualMachineProvisionedCondition)).To(BeTrue())
		vmProvisionCondition := conditions.Get(vm, infrav1.VSphereVMVirtualMachineProvisionedCondition)
		g.Expect(vmProvisionCondition.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(vmProvisionCondition.Reason).To(Equal(infrav1.VSphereVMVirtualMachineWaitingForIPAllocationReason))
	})

	t.Run("Deleting a VM with IPAddressClaims", func(t *testing.T) {
		create(infrav1.NetworkSpec{
			Devices: []infrav1.NetworkDeviceSpec{
				{
					NetworkName: "nw-1",
					AddressesFromPools: []infrav1.IPPoolReference{
						{
							APIGroup: poolAPIGroup,
							Kind:     "IPAMPools",
							Name:     "my-ip-pool",
						},
					},
				},
			},
		})()
		vsphereVM.ObjectMeta.Finalizers = []string{infrav1.VMFinalizer}
		vsphereVM.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}

		fakeVMSvc := new(fake_svc.VMService)
		fakeVMSvc.On("DestroyVM", mock.Anything).Return(reconcile.Result{}, services.VirtualMachine{
			Name:     vsphereVM.Name,
			BiosUUID: "265104de-1472-547c-b873-6dc7883fb6cb",
			State:    services.VirtualMachineStateNotFound,
			Network: []infrav1.NetworkStatus{{
				Connected:   new(true),
				IPAddrs:     []string{}, // empty array to show waiting for IP address
				MACAddr:     "blah-mac",
				NetworkName: vsphereVM.Spec.Network.Devices[0].NetworkName,
			}},
		}, nil)
		r := setupReconciler(fakeVMSvc)

		g := NewWithT(t)

		// First reconcile should add the paused condition
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).ToNot(HaveOccurred())
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).ToNot(HaveOccurred())

		vm := &infrav1.VSphereVM{}
		vmKey := util.ObjectKey(vsphereVM)
		g.Expect(apierrors.IsNotFound(r.Client.Get(context.Background(), vmKey, vm))).To(BeTrue())

		claim := &ipamv1.IPAddressClaim{}
		ipacKey := util.ObjectKey(ipAddressClaim)
		g.Expect(r.Client.Get(context.Background(), ipacKey, claim)).To(Succeed())
		g.Expect(claim.ObjectMeta.Finalizers).NotTo(ContainElement(infrav1.IPAddressClaimFinalizer))
	})

	t.Run("Deleting a VM whose VSphereMachine is already absent", func(t *testing.T) {
		for _, tt := range []struct {
			name                 string
			state                services.VirtualMachineState
			destroyErr           error
			claimUpdateError     bool
			missingBIOSUUID      bool
			ownerLookupError     bool
			infraLookupError     bool
			infraMissing         bool
			identityMissing      bool
			moduleFeatureEnabled bool
			disableClusterModule bool
			wantModuleUUID       *string
			wantError            string
			wantFinalizers       bool
		}{
			{
				name: "external VM already absent",
			},
			{
				name:  "recorded module ignored when feature disabled",
				state: services.VirtualMachineStateNotFound,
			},
			{
				name:                 "recorded module ignored when cluster modules disabled",
				state:                services.VirtualMachineStateNotFound,
				moduleFeatureEnabled: true,
				disableClusterModule: true,
			},
			{
				name:                 "recorded module used when enabled",
				state:                services.VirtualMachineStateNotFound,
				moduleFeatureEnabled: true,
				wantModuleUUID:       ptr.To("surviving-module"),
			},
			{
				name:           "external VM lookup denied",
				destroyErr:     fmt.Errorf("vCenter lookup denied"),
				wantError:      "vCenter lookup denied",
				wantFinalizers: true,
			},
			{
				name:           "external deletion still pending",
				state:          services.VirtualMachineStatePending,
				wantFinalizers: true,
			},
			{
				name:             "IP claim cleanup fails",
				state:            services.VirtualMachineStateNotFound,
				claimUpdateError: true,
				wantError:        "IP claim update denied",
				wantFinalizers:   true,
			},
			{
				name:            "no BIOS UUID must not fall back to a VM name",
				missingBIOSUUID: true,
				wantError:       "BIOS UUID",
				wantFinalizers:  true,
			},
			{
				name:             "owner lookup forbidden is not owner absence",
				ownerLookupError: true,
				wantError:        "forbidden",
				wantFinalizers:   true,
			},
			{
				name:             "infrastructure lookup forbidden is not VM absence",
				infraLookupError: true,
				wantError:        "forbidden",
				wantFinalizers:   true,
			},
			{
				name:           "infrastructure NotFound is not VM absence",
				infraMissing:   true,
				wantError:      "cannot retrieve vCenter session for VSphereVM deletion",
				wantFinalizers: true,
			},
			{
				name:            "referenced credentials must remain available",
				identityMissing: true,
				wantError:       "failed to get credentials from IdentityRef",
				wantFinalizers:  true,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				g := NewWithT(t)
				ctx := context.Background()
				create(infrav1.NetworkSpec{Devices: []infrav1.NetworkDeviceSpec{{
					NetworkName: "nw-1",
					AddressesFromPools: []infrav1.IPPoolReference{{
						APIGroup: poolAPIGroup,
						Kind:     "IPAMPools",
						Name:     "my-ip-pool",
					}},
				}}})()
				utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.NodeAntiAffinity, tt.moduleFeatureEnabled)
				vsphereCluster.Spec.DisableClusterModule = ptr.To(tt.disableClusterModule)
				vsphereVM.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				cluster.Spec.Paused = ptr.To(false)
				vsphereVM.Finalizers = append(vsphereVM.Finalizers, "test/retain")
				vsphereVM.Spec.BiosUUID = "00000000-0000-0000-0000-000000000000"
				if tt.missingBIOSUUID {
					vsphereVM.Spec.BiosUUID = ""
				}
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "vm-credentials", Namespace: "test"},
					Data: map[string][]byte{
						identity.UsernameKey: []byte(simr.Username()),
						identity.PasswordKey: []byte(simr.Password()),
					},
				}
				vsphereCluster.Spec.IdentityRef = infrav1.VSphereIdentityReference{Kind: infrav1.SecretKind, Name: secret.Name}
				if !tt.identityMissing {
					initObjs = append(initObjs, secret)
				}
				vsphereVM.Status.ModuleUUID = ptr.To("surviving-module")
				g.Expect(vsphereVM.Annotations).NotTo(HaveKey(clusterv1.PausedAnnotation))
				g.Expect(ptr.Deref(cluster.Spec.Paused, false)).To(BeFalse())

				// Exercise real vCenter absence detection; use the existing service mock
				// only for pending operations and errors at the external boundary.
				var vmService services.VirtualMachineService = &govmomi.VMService{}
				if tt.state != "" || tt.destroyErr != nil || tt.missingBIOSUUID || tt.ownerLookupError || tt.infraLookupError || tt.infraMissing || tt.identityMissing {
					fakeVMSvc := new(fake_svc.VMService)
					if !tt.missingBIOSUUID && !tt.ownerLookupError && !tt.infraLookupError && !tt.infraMissing && !tt.identityMissing {
						fakeVMSvc.On("DestroyVM", mock.Anything).Run(func(args mock.Arguments) {
							vmCtx := args.Get(0).(*capvcontext.VMContext)
							g.Expect(vmCtx.ClusterModuleInfo).To(Equal(tt.wantModuleUUID))
						}).Return(reconcile.Result{}, services.VirtualMachine{
							Name: vsphereVM.Name, State: tt.state,
						}, tt.destroyErr)
					}
					vmService = fakeVMSvc
				}
				r := setupReconciler(vmService)
				r.Username, r.Password = "unused-manager-user", "unused-manager-password"
				g.Expect(r.Client.Delete(ctx, vsphereMachine)).To(Succeed())
				g.Expect(apierrors.IsNotFound(r.Client.Get(ctx, util.ObjectKey(vsphereMachine), &infrav1.VSphereMachine{}))).To(BeTrue())
				if tt.infraMissing {
					g.Expect(r.Client.Delete(ctx, vsphereCluster)).To(Succeed())
				}
				r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*infrav1.VSphereMachine); ok && tt.ownerLookupError {
							return apierrors.NewForbidden(infrav1.GroupVersion.WithResource("vspheremachines").GroupResource(), key.Name, fmt.Errorf("owner lookup denied"))
						}
						if _, ok := obj.(*infrav1.VSphereCluster); ok && tt.infraLookupError {
							return apierrors.NewForbidden(infrav1.GroupVersion.WithResource("vsphereclusters").GroupResource(), key.Name, fmt.Errorf("infrastructure lookup denied"))
						}
						return c.Get(ctx, key, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*ipamv1.IPAddressClaim); ok && tt.claimUpdateError {
							return fmt.Errorf("IP claim update denied")
						}
						return c.Update(ctx, obj, opts...)
					},
				})

				// First reconcile initializes the unpaused condition.
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
				g.Expect(err).NotTo(HaveOccurred())
				_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
				if tt.wantError != "" {
					g.Expect(err).To(MatchError(ContainSubstring(tt.wantError)))
				} else {
					g.Expect(err).NotTo(HaveOccurred())
				}
				vm := &infrav1.VSphereVM{}
				g.Expect(r.Client.Get(ctx, util.ObjectKey(vsphereVM), vm)).To(Succeed())
				g.Expect(vm.Finalizers).To(ContainElement("test/retain"))
				g.Expect(slices.Contains(vm.Finalizers, infrav1.VMFinalizer)).To(Equal(tt.wantFinalizers))
				claim := &ipamv1.IPAddressClaim{}
				g.Expect(r.Client.Get(ctx, util.ObjectKey(ipAddressClaim), claim)).To(Succeed())
				g.Expect(slices.Contains(claim.Finalizers, infrav1.IPAddressClaimFinalizer)).To(Equal(tt.wantFinalizers))
				if !tt.wantFinalizers {
					// Cleanup remains safe when reconciled again after completion.
					_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
					g.Expect(err).NotTo(HaveOccurred())
				}
			})
		}
	})
}

func TestVmReconciler_WaitingForStaticIPAllocation(t *testing.T) {
	tests := []struct {
		name       string
		devices    []infrav1.NetworkDeviceSpec
		shouldWait bool
	}{
		{
			name:       "for one n/w device with DHCP set to true",
			devices:    []infrav1.NetworkDeviceSpec{{DHCP4: new(true), NetworkName: "nw-1"}},
			shouldWait: false,
		},
		{
			name: "for multiple n/w devices with DHCP set and unset",
			devices: []infrav1.NetworkDeviceSpec{
				{DHCP4: new(true), NetworkName: "nw-1"},
				{NetworkName: "nw-2"},
			},
			shouldWait: true,
		},
		{
			name: "for multiple n/w devices with static IP address specified",
			devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1", IPAddrs: []string{"192.168.1.2/32"}},
				{NetworkName: "nw-2"},
			},
			shouldWait: true,
		},
		{
			name: "for single n/w devices with DHCP4, DHCP6 & IP address unset",
			devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1"},
			},
			shouldWait: true,
		},
		{
			name: "for multiple n/w devices with DHCP4, DHCP6 & IP address unset",
			devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1"},
				{NetworkName: "nw-2"},
			},
			shouldWait: true,
		},
		{
			name: "for one n/w devices with SkipIPAllocation set",
			devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1", SkipIPAllocation: new(true)},
			},
			shouldWait: false,
		},
		{
			name: "for multiple n/w devices with SkipIPAllocation set for the second one",
			devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1", IPAddrs: []string{"192.168.1.2/32"}},
				{NetworkName: "nw-2", SkipIPAllocation: new(true)},
			},
			shouldWait: false,
		},
		{
			name: "for multiple n/w devices with SkipIPAllocation set only for one",
			devices: []infrav1.NetworkDeviceSpec{
				{NetworkName: "nw-1"},
				{NetworkName: "nw-2", SkipIPAllocation: new(true)},
			},
			shouldWait: true,
		},
	}

	controllerManagerCtx := fake.NewControllerManagerContext()
	vmContext := fake.NewVMContext(context.Background(), controllerManagerCtx)
	r := vmReconciler{ControllerManagerContext: controllerManagerCtx}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vmContext.VSphereVM.Spec.Network = infrav1.NetworkSpec{Devices: tt.devices}
			isWaiting := r.isWaitingForStaticIPAllocation(vmContext)
			g := NewWithT(t)
			g.Expect(isWaiting).To(Equal(tt.shouldWait))
		})
	}
}

func TestRetrievingVCenterCredentialsFromCluster(t *testing.T) {
	// initializing a fake server to replace the vSphere endpoint
	model := simulator.VPX()
	model.Host = 0

	simr, err := vcsim.NewBuilder().WithModel(model).Build()
	if err != nil {
		t.Fatalf("unable to create simulator: %s", err)
	}
	defer simr.Destroy()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "creds-secret",
			Namespace: "test",
		},
		Data: map[string][]byte{
			identity.UsernameKey: []byte(simr.Username()),
			identity.PasswordKey: []byte(simr.Password()),
		},
	}

	vsphereCluster := &infrav1.VSphereCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "valid-vsphere-cluster",
			Namespace: "test",
		},
		Spec: infrav1.VSphereClusterSpec{
			IdentityRef: infrav1.VSphereIdentityReference{
				Kind: infrav1.SecretKind,
				Name: secret.Name,
			},
		},
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: "test",
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: "valid-cluster",
			},
		},
	}

	vsphereMachine := &infrav1.VSphereMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo-vm",
			Namespace: "test",
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: "valid-cluster",
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: "foo"}},
		},
	}

	vsphereVM := &infrav1.VSphereVM{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: "test",
			Finalizers: []string{
				infrav1.VMFinalizer,
			},
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: "valid-cluster",
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: infrav1.GroupVersion.String(), Kind: "VSphereMachine", Name: "foo-vm"}},
			// To make sure PatchHelper does not error out
			ResourceVersion: "1234",
		},
		Spec: infrav1.VSphereVMSpec{
			VirtualMachineCloneSpec: infrav1.VirtualMachineCloneSpec{
				Server: simr.ServerURL().Host,
				Network: infrav1.NetworkSpec{
					Devices: []infrav1.NetworkDeviceSpec{
						{NetworkName: "nw-1"},
						{NetworkName: "nw-2"},
					},
				},
			},
		},
		Status: infrav1.VSphereVMStatus{},
	}

	t.Run("Retrieve credentials from cluster", func(t *testing.T) {
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid-cluster",
				Namespace: "test",
			},
			Spec: clusterv1.ClusterSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					Name: vsphereCluster.Name,
				},
			},
		}

		initObjs := createMachineOwnerHierarchy(machine)
		initObjs = append(initObjs, secret, vsphereVM, vsphereMachine, machine, cluster, vsphereCluster)
		controllerMgrContext := fake.NewControllerManagerContext(initObjs...)

		r := vmReconciler{
			Recorder:                 apirecord.NewFakeRecorder(100),
			ControllerManagerContext: controllerMgrContext,
		}

		g := NewWithT(t)
		// First reconcile should add the paused condition
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).NotTo(HaveOccurred())

		vm := &infrav1.VSphereVM{}
		vmKey := util.ObjectKey(vsphereVM)
		g.Expect(r.Client.Get(context.Background(), vmKey, vm)).To(Succeed())
		g.Expect(conditions.IsTrue(vm, infrav1.VSphereVMVCenterAvailableCondition)).To(BeTrue())
	},
	)

	t.Run("Error if cluster infrastructureRef is nil", func(t *testing.T) {
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid-cluster",
				Namespace: "test",
			},

			// InfrastructureRef is not set so we should get an error.
			Spec: clusterv1.ClusterSpec{
				// InfrastructureRef not set.
			},
		}
		initObjs := createMachineOwnerHierarchy(machine)
		initObjs = append(initObjs, secret, vsphereVM, vsphereMachine, machine, cluster, vsphereCluster)
		controllerMgrContext := fake.NewControllerManagerContext(initObjs...)

		r := vmReconciler{
			Recorder:                 apirecord.NewFakeRecorder(100),
			ControllerManagerContext: controllerMgrContext,
		}

		g := NewWithT(t)
		// First reconcile should add the paused condition
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).ToNot(HaveOccurred())
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: util.ObjectKey(vsphereVM)})
		g.Expect(err).To(HaveOccurred())
	},
	)
}

func Test_reconcile(t *testing.T) {
	ns := "test"
	vsphereCluster := &infrav1.VSphereCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "valid-vsphere-cluster",
			Namespace: ns,
		},
		Spec: infrav1.VSphereClusterSpec{},
	}
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: ns,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: "valid-cluster",
			},
		},
	}
	vsphereVM := &infrav1.VSphereVM{
		TypeMeta: metav1.TypeMeta{
			APIVersion: infrav1.GroupVersion.String(),
			Kind:       "VSphereVM",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: ns,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: "valid-cluster",
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: infrav1.GroupVersion.String(), Kind: "VSphereMachine", Name: "foo-vm"}},
			Finalizers:      []string{infrav1.VMFinalizer},
		},
		Spec: infrav1.VSphereVMSpec{},
	}

	setupReconciler := func(vmService services.VirtualMachineService, initObjs ...client.Object) vmReconciler {
		return vmReconciler{
			Recorder:                 apirecord.NewFakeRecorder(100),
			ControllerManagerContext: fake.NewControllerManagerContext(initObjs...),
			VMService:                vmService,
		}
	}

	t.Run("during VM creation", func(t *testing.T) {
		initObjs := []client.Object{vsphereCluster, machine, vsphereVM}
		t.Run("when info cannot be fetched", func(t *testing.T) {
			t.Run("when anti affinity feature gate is turned off", func(t *testing.T) {
				fakeVMSvc := new(fake_svc.VMService)
				fakeVMSvc.On("ReconcileVM", mock.Anything).Return(services.VirtualMachine{
					Name:     vsphereVM.Name,
					BiosUUID: "265104de-1472-547c-b873-6dc7883fb6cb",
					State:    services.VirtualMachineStateReady,
				}, nil)
				r := setupReconciler(fakeVMSvc, initObjs...)
				_, err := r.reconcile(ctx, &capvcontext.VMContext{
					ControllerManagerContext: r.ControllerManagerContext,
					VSphereVM:                vsphereVM,
				}, fetchClusterModuleInput{
					VSphereCluster: vsphereCluster,
					Machine:        machine,
				})

				g := NewWithT(t)
				g.Expect(err).NotTo(HaveOccurred())
			})

			t.Run("when anti affinity feature gate is turned on", func(t *testing.T) {
				utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.NodeAntiAffinity, true)
				r := setupReconciler(new(fake_svc.VMService), initObjs...)
				_, err := r.reconcile(ctx, &capvcontext.VMContext{
					ControllerManagerContext: r.ControllerManagerContext,
					VSphereVM:                vsphereVM,
				}, fetchClusterModuleInput{
					VSphereCluster: vsphereCluster,
					Machine:        machine,
				})

				g := NewWithT(t)
				g.Expect(err).To(HaveOccurred())
			})
		})

		t.Run("when info can be fetched", func(t *testing.T) {
			objsWithHierarchy := initObjs
			objsWithHierarchy = append(objsWithHierarchy, createMachineOwnerHierarchy(machine)...)
			fakeVMSvc := new(fake_svc.VMService)
			fakeVMSvc.On("ReconcileVM", mock.Anything).Return(services.VirtualMachine{
				Name:     vsphereVM.Name,
				BiosUUID: "265104de-1472-547c-b873-6dc7883fb6cb",
				State:    services.VirtualMachineStateReady,
				VMRef:    "VirtualMachine:vm-129",
			}, nil)

			r := setupReconciler(fakeVMSvc, objsWithHierarchy...)
			_, err := r.reconcile(ctx, &capvcontext.VMContext{
				ControllerManagerContext: r.ControllerManagerContext,
				VSphereVM:                vsphereVM,
			}, fetchClusterModuleInput{
				VSphereCluster: vsphereCluster,
				Machine:        machine,
			})

			g := NewWithT(t)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(vsphereVM.Status.VMRef).To(Equal("VirtualMachine:vm-129"))
		})
	})

	t.Run("during VM deletion", func(t *testing.T) {
		deletedVM := vsphereVM.DeepCopy()
		deletedVM.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		deletedVM.Finalizers = append(deletedVM.Finalizers, "keep-this-for-the-test")

		fakeVMSvc := new(fake_svc.VMService)
		fakeVMSvc.On("DestroyVM", mock.Anything).Return(reconcile.Result{}, services.VirtualMachine{
			Name:     deletedVM.Name,
			BiosUUID: "265104de-1472-547c-b873-6dc7883fb6cb",
			State:    services.VirtualMachineStateNotFound,
		}, nil)

		initObjs := []client.Object{vsphereCluster, machine, deletedVM}
		t.Run("when info can be fetched", func(t *testing.T) {
			objsWithHierarchy := initObjs
			objsWithHierarchy = append(objsWithHierarchy, createMachineOwnerHierarchy(machine)...)

			r := setupReconciler(fakeVMSvc, objsWithHierarchy...)
			_, err := r.reconcile(ctx, &capvcontext.VMContext{
				ControllerManagerContext: r.ControllerManagerContext,
				VSphereVM:                deletedVM,
			}, fetchClusterModuleInput{
				VSphereCluster: vsphereCluster,
				Machine:        machine,
			})

			g := NewWithT(t)
			g.Expect(err).NotTo(HaveOccurred())
		})

		t.Run("when info cannot be fetched", func(t *testing.T) {
			r := setupReconciler(fakeVMSvc, initObjs...)
			_, err := r.reconcile(ctx, &capvcontext.VMContext{
				ControllerManagerContext: r.ControllerManagerContext,
				VSphereVM:                deletedVM,
			}, fetchClusterModuleInput{
				VSphereCluster: vsphereCluster,
				Machine:        machine,
			})

			g := NewWithT(t)
			// Assertion to verify that cluster module info is not mandatory
			g.Expect(err).NotTo(HaveOccurred())
		})
	})
}

func createMachineOwnerHierarchy(machine *clusterv1.Machine) []client.Object {
	machine.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "MachineSet",
			Name:       fmt.Sprintf("%s-ms", machine.Name),
		},
	}

	var (
		objs           []client.Object //nolint:prealloc
		clusterName, _ = machine.Labels[clusterv1.ClusterNameLabel]
	)

	objs = append(
		objs,
		&clusterv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-ms", machine.Name),
				Namespace: machine.Namespace,
				Labels: map[string]string{
					clusterv1.ClusterNameLabel: clusterName,
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: clusterv1.GroupVersion.String(),
						Kind:       "MachineDeployment",
						Name:       fmt.Sprintf("%s-md", machine.Name),
					},
				},
			},
		},
		&clusterv1.MachineDeployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-md", machine.Name),
				Namespace: machine.Namespace,
				Labels: map[string]string{
					clusterv1.ClusterNameLabel: clusterName,
				},
			},
		})
	return objs
}
