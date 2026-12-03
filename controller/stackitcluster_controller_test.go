/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/stackitcloud/cluster-api-provider-stackit/api/v1alpha1"
	"github.com/stackitcloud/cluster-api-provider-stackit/cloud"
	cloudfake "github.com/stackitcloud/cluster-api-provider-stackit/cloud/fake"
	"github.com/stackitcloud/cluster-api-provider-stackit/cloud/services/network"
	"github.com/stackitcloud/cluster-api-provider-stackit/cloud/services/securitygroup"
	"github.com/stackitcloud/cluster-api-provider-stackit/cloud/services/server"
	"github.com/stackitcloud/cluster-api-provider-stackit/cloud/services/shared"
	"github.com/stackitcloud/cluster-api-provider-stackit/feature"
	"github.com/stackitcloud/cluster-api-provider-stackit/scope"
)

type dummyConn struct {
	net.Conn
}

func (dummyConn) Close() error { return nil }

var _ = Describe("StackitCluster Controller", func() {
	const namespace = "default"

	var (
		ctx          context.Context
		clusterName  string
		credentials  string
		fakeCloud    *cloudfake.Client
		reconciler   *StackitClusterReconciler
		request      reconcile.Request
		stackitKey   types.NamespacedName
		stackitClust *infrav1.StackitCluster
	)

	BeforeEach(func() {
		ctx = context.Background()
		clusterName = fmt.Sprintf("cluster-%d", time.Now().UnixNano())
		credentials = "stackit-credentials-" + clusterName
		stackitKey = types.NamespacedName{Namespace: namespace, Name: clusterName}
		request = reconcile.Request{NamespacedName: stackitKey}
		fakeCloud = cloudfake.New(network.Network{ID: testNetworkID, Name: "network"})
		reconciler = &StackitClusterReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			CloudClientFactory: func(context.Context, cloud.Credentials) (cloud.Client, error) {
				return fakeCloud, nil
			},
		}

		createCredentialsSecret(ctx, credentials, namespace, testProjectID)
		createOwnerCluster(ctx, clusterName)
		stackitClust = newStackitCluster(clusterName, namespace, true)
		stackitClust.Spec.CredentialsSecretRef.Name = credentials
		Expect(k8sClient.Create(ctx, stackitClust)).To(Succeed())
	})

	AfterEach(func() {
		deleteIfExists(ctx, stackitClust)
		deleteIfExists(ctx, &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace}})
		deleteIfExists(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: credentials, Namespace: namespace}})
	})

	It("creates the API server load balancer and publishes the control plane endpoint", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())
		Expect(got.Spec.ControlPlaneEndpoint).To(Equal(clusterv1.APIEndpoint{Host: "203.0.113.10", Port: 6443}))
		Expect(got.Status.APIServerEndpoint).To(Equal(got.Spec.ControlPlaneEndpoint))
		Expect(got.Status.APIServerLoadBalancerID).NotTo(BeEmpty())
		Expect(got.Status.FailureDomains).To(ConsistOf(
			clusterv1.FailureDomain{Name: "eu01-1", ControlPlane: new(true), Attributes: map[string]string{"region": "eu01"}},
			clusterv1.FailureDomain{Name: "eu01-2", ControlPlane: new(true), Attributes: map[string]string{"region": "eu01"}},
			clusterv1.FailureDomain{Name: "eu01-3", ControlPlane: new(true), Attributes: map[string]string{"region": "eu01"}},
		))
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1))
		expectCondition(got.Status.Conditions, infrav1.ClusterReadyCondition, metav1.ConditionTrue, "Available")
		expectCondition(got.Status.Conditions, infrav1.ClusterNetworkReadyCondition, metav1.ConditionTrue, "Available")
		expectCondition(got.Status.Conditions, infrav1.ClusterLoadBalancerReadyCondition, metav1.ConditionTrue, "Available")
		Expect(got.Status.Network.ID).To(Equal(testNetworkID))
		Expect(got.Status.Network.Managed).To(BeFalse())
	})

	It("creates and manages a dedicated network when network ID is omitted", func() {
		createOwnerCluster(ctx, clusterName+"-managed-net")
		defer deleteIfExists(ctx, &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-managed-net", Namespace: namespace},
		})
		managedCluster := newStackitCluster(clusterName+"-managed-net", namespace, false)
		managedCluster.Spec.CredentialsSecretRef.Name = credentials
		managedCluster.Spec.Network.ID = ""
		Expect(k8sClient.Create(ctx, managedCluster)).To(Succeed())
		defer deleteIfExists(ctx, managedCluster)

		key := types.NamespacedName{Namespace: namespace, Name: managedCluster.Name}
		req := reconcile.Request{NamespacedName: key}

		result, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())
		Expect(got.Status.Network.ID).NotTo(BeEmpty())
		Expect(got.Status.Network.Managed).To(BeTrue())
		expectCondition(got.Status.Conditions, infrav1.ClusterNetworkReadyCondition, metav1.ConditionTrue, "Available")

		By("deleting the managed cluster and ensuring the network is deleted")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		_, err = fakeCloud.GetNetwork(ctx, got.Status.Network.ID)
		Expect(shared.IsNotFound(err)).To(BeTrue(), "managed network should be deleted on cluster teardown")
	})

	It("resolves and deletes managed network via tags even when status.network was lost", func() {
		createOwnerCluster(ctx, clusterName+"-lost-status")
		defer deleteIfExists(ctx, &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-lost-status", Namespace: namespace},
		})
		clusterLostStatus := newStackitCluster(clusterName+"-lost-status", namespace, false)
		clusterLostStatus.Spec.CredentialsSecretRef.Name = credentials
		clusterLostStatus.Spec.Network.ID = ""
		Expect(k8sClient.Create(ctx, clusterLostStatus)).To(Succeed())
		defer deleteIfExists(ctx, clusterLostStatus)

		key := types.NamespacedName{Namespace: namespace, Name: clusterLostStatus.Name}
		req := reconcile.Request{NamespacedName: key}

		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		createdNetID := got.Status.Network.ID
		Expect(createdNetID).NotTo(BeEmpty())

		By("wiping the persisted network status as if patch failed")
		got.Status.Network = infrav1.StackitNetworkStatus{}
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())

		By("deleting the cluster and verifying tag fallback finds and deletes the network")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		_, err = fakeCloud.GetNetwork(ctx, createdNetID)
		Expect(shared.IsNotFound(err)).To(BeTrue(), "network should be deleted via tag fallback")
	})

	It("requeues deletion with condition when managed network has attached resources", func() {
		createOwnerCluster(ctx, clusterName+"-net-conflict")
		defer deleteIfExists(ctx, &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-net-conflict", Namespace: namespace},
		})
		clusterConflict := newStackitCluster(clusterName+"-net-conflict", namespace, false)
		clusterConflict.Spec.CredentialsSecretRef.Name = credentials
		clusterConflict.Spec.Network.ID = ""
		Expect(k8sClient.Create(ctx, clusterConflict)).To(Succeed())
		defer deleteIfExists(ctx, clusterConflict)

		key := types.NamespacedName{Namespace: namespace, Name: clusterConflict.Name}
		req := reconcile.Request{NamespacedName: key}

		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())

		By("injecting a conflict error on network delete")
		fakeCloud.FailNextDeleteNetwork = fmt.Errorf("ports still attached: %w", shared.ErrConflict)

		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		result, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		expectCondition(got.Status.Conditions, infrav1.ClusterNetworkReadyCondition, metav1.ConditionFalse, "NetworkInUse")
	})

	It("skips control plane initialization when ExternallyManagedControlPlane feature gate is disabled", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.APIServerLoadBalancer.Enabled = false
		got.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "198.51.100.10", Port: 6443}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		dialCalled := false
		reconciler.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(dialCalled).To(BeFalse())

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())
		Expect(got.Status.APIServerEndpoint.Host).To(Equal("198.51.100.10"))
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0))
		expectCondition(got.Status.Conditions, infrav1.ClusterLoadBalancerReadyCondition, metav1.ConditionTrue, "Skipped")

		ownerCluster := &clusterv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: clusterName}, ownerCluster)).To(Succeed())
		Expect(ptr.Deref(ownerCluster.Status.Initialization.ControlPlaneInitialized, false)).To(BeFalse())
	})

	It("uses an externally provided control plane endpoint when load balancer creation is disabled and initializes control plane", func() {
		featuregatetesting.SetFeatureGateDuringTest(GinkgoTB(), feature.Gates, feature.ExternallyManagedControlPlane, true)
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.APIServerLoadBalancer.Enabled = false
		got.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "198.51.100.10", Port: 6443}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		var dialedAddr string
		reconciler.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialedAddr = addr
			return dummyConn{}, nil
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())
		Expect(got.Status.APIServerEndpoint.Host).To(Equal("198.51.100.10"))
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0))
		expectCondition(got.Status.Conditions, infrav1.ClusterLoadBalancerReadyCondition, metav1.ConditionTrue, "Skipped")
		Expect(dialedAddr).To(Equal("198.51.100.10:6443"))

		ownerCluster := &clusterv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: clusterName}, ownerCluster)).To(Succeed())
		Expect(ownerCluster.Status.Initialization.ControlPlaneInitialized).NotTo(BeNil())
		Expect(*ownerCluster.Status.Initialization.ControlPlaneInitialized).To(BeTrue())
		expectCondition(ownerCluster.Status.Conditions, clusterv1.ClusterControlPlaneInitializedCondition, metav1.ConditionTrue, clusterv1.ClusterControlPlaneInitializedReason)
	})

	It("returns an error for backoff when external control plane endpoint connectivity check fails", func() {
		featuregatetesting.SetFeatureGateDuringTest(GinkgoTB(), feature.Gates, feature.ExternallyManagedControlPlane, true)
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.APIServerLoadBalancer.Enabled = false
		got.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "198.51.100.10", Port: 6443}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		reconciler.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		}

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("verify control plane endpoint connectivity 198.51.100.10:6443"))

		ownerCluster := &clusterv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: clusterName}, ownerCluster)).To(Succeed())
		Expect(ptr.Deref(ownerCluster.Status.Initialization.ControlPlaneInitialized, false)).To(BeFalse())
	})

	It("skips connectivity check when control plane is already initialized", func() {
		featuregatetesting.SetFeatureGateDuringTest(GinkgoTB(), feature.Gates, feature.ExternallyManagedControlPlane, true)
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.APIServerLoadBalancer.Enabled = false
		got.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "198.51.100.10", Port: 6443}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		ownerCluster := &clusterv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: clusterName}, ownerCluster)).To(Succeed())
		patch := client.MergeFrom(ownerCluster.DeepCopy())
		ownerCluster.Status.Initialization.ControlPlaneInitialized = new(true)
		meta.SetStatusCondition(&ownerCluster.Status.Conditions, metav1.Condition{
			Type:               clusterv1.ClusterControlPlaneInitializedCondition,
			Status:             metav1.ConditionTrue,
			Reason:             clusterv1.ClusterControlPlaneInitializedReason,
			ObservedGeneration: ownerCluster.Generation,
		})
		Expect(k8sClient.Status().Patch(ctx, ownerCluster, patch)).To(Succeed())

		dialCalled := false
		reconciler.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(dialCalled).To(BeFalse())
	})

	It("skips control plane initialization when cluster has a controlPlaneRef", func() {
		featuregatetesting.SetFeatureGateDuringTest(GinkgoTB(), feature.Gates, feature.ExternallyManagedControlPlane, true)
		ownerCluster := &clusterv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: clusterName}, ownerCluster)).To(Succeed())
		ownerCluster.Spec.ControlPlaneRef = clusterv1.ContractVersionedObjectReference{
			APIGroup: "controlplane.cluster.x-k8s.io",
			Kind:     "KubeadmControlPlane",
			Name:     clusterName + "-cp",
		}
		Expect(k8sClient.Update(ctx, ownerCluster)).To(Succeed())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.APIServerLoadBalancer.Enabled = false
		got.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "198.51.100.20", Port: 6443}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		dialCalled := false
		reconciler.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(dialCalled).To(BeFalse())

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: clusterName}, ownerCluster)).To(Succeed())
		Expect(ptr.Deref(ownerCluster.Status.Initialization.ControlPlaneInitialized, false)).To(BeFalse())
	})

	It("creates the bastion and publishes its public IP when enabled", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())
		Expect(got.Status.Bastion.ServerID).NotTo(BeEmpty())
		Expect(got.Status.Bastion.PublicIPID).NotTo(BeEmpty())
		Expect(got.Status.Bastion.PublicIP).To(Equal("203.0.113.22"))
		Expect(got.Status.Bastion.SecurityGroupID).NotTo(BeEmpty())
		Expect(fakeCloud.ServerCount()).To(Equal(1))
		Expect(fakeCloud.PublicIPCount()).To(Equal(1))
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(2))
		Expect(fakeCloud.SecurityGroupRules(got.Status.Bastion.SecurityGroupID)).To(ConsistOf(
			securitygroup.Rule{
				Direction: securitygroup.DirectionIngress,
				Protocol:  securitygroup.ProtocolTCP,
				PortMin:   22,
				PortMax:   22,
				IPRange:   "203.0.113.10/32",
			},
			securitygroup.Rule{
				Direction: securitygroup.DirectionEgress,
			},
		))
		nodeSG := fakeCloud.FindSecurityGroupByTags(scope.NodeSSHTags(got))
		Expect(nodeSG).NotTo(BeNil())
		Expect(fakeCloud.SecurityGroupRules(nodeSG.ID)).To(ConsistOf(
			securitygroup.Rule{
				Direction:             securitygroup.DirectionIngress,
				Protocol:              securitygroup.ProtocolTCP,
				PortMin:               22,
				PortMax:               22,
				RemoteSecurityGroupID: got.Status.Bastion.SecurityGroupID,
			},
			securitygroup.Rule{
				Direction: securitygroup.DirectionEgress,
			},
		))
		expectCondition(got.Status.Conditions, infrav1.ClusterBastionReadyCondition, metav1.ConditionTrue, "Available")
	})

	It("reports a failed bastion server with its own reason", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		fakeCloud.SetServerState(got.Status.Bastion.ServerID, "ERROR", "")

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(15 * time.Second))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		expectCondition(got.Status.Conditions, infrav1.ClusterBastionReadyCondition, metav1.ConditionFalse, "InstanceFailed")
		condition := meta.FindStatusCondition(got.Status.Conditions, infrav1.ClusterBastionReadyCondition)
		Expect(condition.Message).To(Equal("bastion server failed (state ERROR)"))
	})

	It("deletes existing bastion resources when bastion is disabled", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(2))
		nodeSG := fakeCloud.FindSecurityGroupByTags(scope.NodeSSHTags(got))
		Expect(nodeSG).NotTo(BeNil())
		stackitMachine := newStackitMachine(got.Name+"-worker-0", got.Namespace, "worker-0")
		stackitMachine.Spec.SecurityGroups = []string{nodeSG.ID}
		machineScope, err := scope.NewMachineScope(
			k8sClient,
			&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: got.Name, Namespace: got.Namespace}},
			&clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker-0", UID: "uid-1"}},
			got,
			stackitMachine,
		)
		Expect(err).NotTo(HaveOccurred())
		machineScope.SetCloudClient(fakeCloud)
		Expect(server.New(machineScope).Reconcile(ctx)).To(Succeed())
		workerServerID := stackitMachine.Status.InstanceID
		Expect(fakeCloud.ServerHasSecurityGroup(workerServerID, nodeSG.ID)).To(BeTrue())

		got.Spec.Bastion.Enabled = false
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Bastion).To(Equal(infrav1.StackitBastionStatus{}))
		Expect(fakeCloud.ServerHasSecurityGroup(workerServerID, nodeSG.ID)).To(BeFalse())
		Expect(fakeCloud.ServerCount()).To(Equal(1))
		Expect(fakeCloud.PublicIPCount()).To(Equal(0))
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(0))
		expectCondition(got.Status.Conditions, infrav1.ClusterBastionReadyCondition, metav1.ConditionTrue, "Skipped")
	})

	It("deletes bastion resources during cluster deletion", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Bastion.PublicIP).NotTo(BeEmpty())
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(2))
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.ServerCount()).To(Equal(0))
		Expect(fakeCloud.PublicIPCount()).To(Equal(0))
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(0))
		Eventually(func() bool {
			err := k8sClient.Get(ctx, stackitKey, &infrav1.StackitCluster{})
			return apierrors.IsNotFound(err)
		}).Should(BeTrue())
	})

	It("cleans up bastion resources during deletion even when bastion status was never persisted", func() {
		// A bastion whose status patch never landed must still be cleaned up, so
		// cleanup follows the spec flag rather than persisted status.
		createOwnerCluster(ctx, clusterName+"-nolb")
		defer deleteIfExists(ctx, &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-nolb", Namespace: namespace},
		})
		lbDisabled := newStackitCluster(clusterName+"-nolb", namespace, false)
		lbDisabled.Spec.CredentialsSecretRef.Name = credentials
		lbDisabled.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Create(ctx, lbDisabled)).To(Succeed())
		defer deleteIfExists(ctx, lbDisabled)

		key := types.NamespacedName{Namespace: namespace, Name: lbDisabled.Name}
		req := reconcile.Request{NamespacedName: key}
		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Bastion.ServerID).NotTo(BeEmpty())
		Expect(fakeCloud.ServerCount()).To(Equal(1))

		By("losing the persisted bastion status, as if the patch never landed")
		got.Status.Bastion = infrav1.StackitBastionStatus{}
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Bastion).To(Equal(infrav1.StackitBastionStatus{}))
		Expect(got.Status.APIServerLoadBalancerID).To(BeEmpty())

		By("deleting the cluster")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.ServerCount()).To(Equal(0),
			"bastion server leaked because cleanup was gated on status alone")
		Expect(fakeCloud.PublicIPCount()).To(Equal(0))
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(0))
	})

	It("finalizes deletion when the credentials Secret is already gone", func() {
		// The Secret commonly disappears first during namespace teardown, and
		// without it no cloud client can be built at all.
		createOwnerCluster(ctx, clusterName+"-nocreds")
		defer deleteIfExists(ctx, &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-nocreds", Namespace: namespace},
		})
		orphaned := newStackitCluster(clusterName+"-nocreds", namespace, false)
		orphaned.Spec.CredentialsSecretRef.Name = credentials
		orphaned.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Create(ctx, orphaned)).To(Succeed())
		defer deleteIfExists(ctx, orphaned)

		key := types.NamespacedName{Namespace: namespace, Name: orphaned.Name}
		req := reconcile.Request{NamespacedName: key}
		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		By("removing the credentials Secret, as namespace teardown would")
		Expect(k8sClient.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: credentials, Namespace: namespace},
		})).To(Succeed())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred(), "deletion must not block on a Secret that can never come back")

		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &infrav1.StackitCluster{}))
		}).Should(BeTrue(), "cluster stayed in Terminating because the finalizer was never removed")
	})

	It("requeues on invalid credentials during deletion and keeps the finalizer until corrected", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())

		reconciler.CloudClientFactory = func(context.Context, cloud.Credentials) (cloud.Client, error) {
			return nil, fmt.Errorf("authenticate: %w", shared.ErrUnauthorized)
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(credentialsRetryRequeueAfter))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeFalse())
		Expect(got.Finalizers).To(ContainElement(infrav1.ClusterFinalizer))
		expectCondition(got.Status.Conditions, infrav1.ClusterCredentialsReadyCondition, metav1.ConditionFalse, "CredentialsInvalid")

		By("correcting the credentials so deletion succeeds")
		reconciler.CloudClientFactory = func(context.Context, cloud.Credentials) (cloud.Client, error) {
			return fakeCloud, nil
		}

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0))
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, stackitKey, &infrav1.StackitCluster{}))
		}).Should(BeTrue())
	})

	It("tears the bastion down when disabled even if its status was never persisted", func() {
		// With the status lost, a status-gated teardown would report the bastion
		// as disabled while leaving port 22 open.
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeCloud.ServerCount()).To(Equal(1))

		By("losing the persisted bastion status and its condition")
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Status.Bastion = infrav1.StackitBastionStatus{}
		got.Status.Conditions = nil
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())

		By("disabling the bastion")
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion.Enabled = false
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.ServerCount()).To(Equal(0),
			"bastion kept running with port 22 open while reporting itself disabled")
		Expect(fakeCloud.PublicIPCount()).To(Equal(0))
	})

	It("tears the bastion down when disabled even if only its status was lost", func() {
		// Narrower than the case above: the condition survives and still reports
		// the bastion as available, only the status fields are gone.
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeCloud.ServerCount()).To(Equal(1))

		By("losing the persisted bastion status while keeping the conditions")
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Status.Bastion = infrav1.StackitBastionStatus{}
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		expectCondition(got.Status.Conditions, infrav1.ClusterBastionReadyCondition, metav1.ConditionTrue, "Available")

		By("disabling the bastion")
		got.Spec.Bastion.Enabled = false
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.ServerCount()).To(Equal(0),
			"bastion kept running because cleanup was gated on the bastion status")
		Expect(fakeCloud.PublicIPCount()).To(Equal(0))
	})

	It("cleans up the load balancer during deletion when it was disabled and its status was lost", func() {
		// Flipping apiServerLoadBalancer.enabled off neither deletes the load
		// balancer nor clears its ID, so deletion cannot rely on either.
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1))

		By("losing the persisted load balancer ID")
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Status.APIServerLoadBalancerID = ""
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())

		By("disabling the load balancer")
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.APIServerLoadBalancer.Enabled = false
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		By("deleting the cluster")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0),
			"load balancer leaked because cleanup was gated on spec and status")
	})

	It("creates the bastion with cloud-init user data from a ConfigMap", func() {
		expectBastionCloudInit(
			ctx, reconciler, request, stackitKey, fakeCloud,
			"ConfigMap", "bastion-cloud-init-"+clusterName,
			"#cloud-config\npackages:\n- htop\n", createCloudInitConfigMap,
		)
	})

	It("creates the bastion with cloud-init user data from a Secret", func() {
		expectBastionCloudInit(
			ctx, reconciler, request, stackitKey, fakeCloud,
			"Secret", "bastion-cloud-init-secret-"+clusterName,
			"#cloud-config\npackages:\n- jq\n", createCloudInitSecret,
		)
	})

	It("marks the bastion not ready when cloud-init ref is missing", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		got.Spec.Bastion.CloudInitRef = &infrav1.StackitBastionCloudInitRef{
			Kind: "ConfigMap",
			Name: "missing-" + clusterName,
			Key:  "userData",
		}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeFalse())
		Expect(fakeCloud.ServerCount()).To(Equal(0))
		expectCondition(got.Status.Conditions, infrav1.ClusterBastionReadyCondition, metav1.ConditionFalse, "CloudInitRefError")
	})

	It("recreates the bastion without tearing down security groups or public IP when referenced cloud-init changes", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		cloudInitName := "bastion-cloud-init-" + clusterName
		createCloudInitConfigMap(ctx, cloudInitName, namespace, "userData", "#cloud-config\npackages:\n- htop\n")
		got.Spec.Bastion = validBastionSpec()
		got.Spec.Bastion.CloudInitRef = &infrav1.StackitBastionCloudInitRef{
			Kind: "ConfigMap",
			Name: cloudInitName,
			Key:  "userData",
		}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		oldServerID := got.Status.Bastion.ServerID
		oldBastionSGID := got.Status.Bastion.SecurityGroupID
		oldPublicIPID := got.Status.Bastion.PublicIPID
		Expect(oldServerID).NotTo(BeEmpty())
		Expect(oldBastionSGID).NotTo(BeEmpty())
		Expect(oldPublicIPID).NotTo(BeEmpty())
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(2))
		nodeSG := fakeCloud.FindSecurityGroupByTags(scope.NodeSSHTags(got))
		Expect(nodeSG).NotTo(BeNil())

		stackitMachine := newStackitMachine(got.Name+"-worker-0", got.Namespace, "worker-0")
		stackitMachine.Spec.SecurityGroups = []string{nodeSG.ID}
		machineScope, err := scope.NewMachineScope(
			k8sClient,
			&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: got.Name, Namespace: got.Namespace}},
			&clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker-0", UID: "uid-1"}},
			got,
			stackitMachine,
		)
		Expect(err).NotTo(HaveOccurred())
		machineScope.SetCloudClient(fakeCloud)
		Expect(server.New(machineScope).Reconcile(ctx)).To(Succeed())
		workerServerID := stackitMachine.Status.InstanceID
		Expect(fakeCloud.ServerHasSecurityGroup(workerServerID, nodeSG.ID)).To(BeTrue())

		configMap := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cloudInitName, Namespace: namespace}, configMap)).To(Succeed())
		configMap.Data["userData"] = "#cloud-config\npackages:\n- jq\n"
		Expect(k8sClient.Update(ctx, configMap)).To(Succeed())

		result, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(fakeCloud.ServerCount()).To(Equal(1))
		Expect(fakeCloud.PublicIPCount()).To(Equal(1))
		Expect(fakeCloud.SecurityGroupCount()).To(Equal(2))
		Expect(fakeCloud.ServerHasSecurityGroup(workerServerID, nodeSG.ID)).To(BeTrue())

		result, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Bastion.ServerID).NotTo(BeEmpty())
		Expect(got.Status.Bastion.ServerID).NotTo(Equal(oldServerID))
		Expect(got.Status.Bastion.SecurityGroupID).To(Equal(oldBastionSGID))
		Expect(got.Status.Bastion.PublicIPID).To(Equal(oldPublicIPID))
		Expect(fakeCloud.ServerHasSecurityGroup(workerServerID, nodeSG.ID)).To(BeTrue())
		Expect(fakeCloud.ServerHasSecurityGroup(got.Status.Bastion.ServerID, oldBastionSGID)).To(BeTrue())
		Expect(fakeCloud.PublicIPAttachedToServer(oldPublicIPID, got.Status.Bastion.ServerID)).To(BeTrue())
		Expect(got.Status.Bastion.CloudInitHash).To(Equal(bastionCloudInitHash([]byte(configMap.Data["userData"]))))
		Expect(string(fakeCloud.ServerUserData(got.Status.Bastion.ServerID))).To(Equal(configMap.Data["userData"]))
	})

	It("recreates the bastion when cloud-init changes even after bastion ServerID was lost from status", func() {
		cloudInitName := "bastion-cloud-init-lost-id-" + clusterName
		expectBastionCloudInit(
			ctx, reconciler, request, stackitKey, fakeCloud,
			"ConfigMap", cloudInitName,
			"#cloud-config\npackages:\n- htop\n", createCloudInitConfigMap,
		)

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		oldServerID := got.Status.Bastion.ServerID

		By("losing Status.Bastion.ServerID while cloud-init changes")
		got.Status.Bastion.ServerID = ""
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())

		configMap := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cloudInitName, Namespace: namespace}, configMap)).To(Succeed())
		configMap.Data["userData"] = "#cloud-config\npackages:\n- jq\n"
		Expect(k8sClient.Update(ctx, configMap)).To(Succeed())

		By("adopting the existing server without overwriting CloudInitHash")
		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Bastion.ServerID).To(Equal(oldServerID))
		Expect(got.Status.Bastion.CloudInitHash).NotTo(Equal(bastionCloudInitHash([]byte(configMap.Data["userData"]))))

		By("detecting the cloud-init drift on the subsequent reconcile and recreating the bastion")
		result, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(fakeCloud.ServerCount()).To(Equal(0))

		result, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Bastion.ServerID).NotTo(Equal(oldServerID))
		Expect(got.Status.Bastion.CloudInitHash).To(Equal(bastionCloudInitHash([]byte(configMap.Data["userData"]))))
		Expect(string(fakeCloud.ServerUserData(got.Status.Bastion.ServerID))).To(Equal(configMap.Data["userData"]))
	})

	It("marks the network not ready when the configured network does not exist", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Network.ID = "99999999-9999-9999-9999-999999999999"
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeFalse())
		expectCondition(got.Status.Conditions, infrav1.ClusterNetworkReadyCondition, metav1.ConditionFalse, "NetworkNotFound")
		expectCondition(got.Status.Conditions, infrav1.ClusterReadyCondition, metav1.ConditionFalse, "NetworkNotFound")
	})

	It("marks conditions not ready when API server load balancer creation fails", func() {
		fakeCloud.FailNextEnsureLB = fmt.Errorf("load balancer creation rejected: %w", shared.ErrInvalidInput)

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeFalse())
		expectCondition(got.Status.Conditions, infrav1.ClusterLoadBalancerReadyCondition, metav1.ConditionFalse, "LoadBalancerError")
	})

	It("marks conditions not ready when bastion creation fails", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		fakeCloud.FailNextCreateServer = fmt.Errorf("bastion creation rejected: %w", shared.ErrInvalidInput)

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeFalse())
		expectCondition(got.Status.Conditions, infrav1.ClusterBastionReadyCondition, metav1.ConditionFalse, "BastionError")
	})

	It("requeues when network lookup returns a transient error", func() {
		fakeCloud.FailNextGetNetwork = fmt.Errorf("temporary network lookup failure: %w", shared.ErrTransient)

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		expectCondition(got.Status.Conditions, infrav1.ClusterNetworkReadyCondition, metav1.ConditionFalse, "NetworkNotFound")
		expectCondition(got.Status.Conditions, infrav1.ClusterReadyCondition, metav1.ConditionFalse, "NetworkNotFound")
	})

	// The requeue is what lets a corrected Secret take effect: nothing else
	// enqueues the cluster once the credentials are rejected.
	It("requeues on unauthorized credentials and recovers once they are corrected", func() {
		reconciler.CloudClientFactory = func(context.Context, cloud.Credentials) (cloud.Client, error) {
			return nil, fmt.Errorf("authenticate: %w", shared.ErrUnauthorized)
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(credentialsRetryRequeueAfter))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeFalse())
		expectCondition(got.Status.Conditions, infrav1.ClusterCredentialsReadyCondition, metav1.ConditionFalse, "CredentialsInvalid")
		expectCondition(got.Status.Conditions, infrav1.ClusterReadyCondition, metav1.ConditionFalse, "CredentialsInvalid")

		By("correcting the credentials")
		reconciler.CloudClientFactory = func(context.Context, cloud.Credentials) (cloud.Client, error) {
			return fakeCloud, nil
		}

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())
		expectCondition(got.Status.Conditions, infrav1.ClusterCredentialsReadyCondition, metav1.ConditionTrue, "Available")
	})

	//nolint:dupl // Pause behavior must be verified independently for the cluster reconciler.
	It("does not call the cloud API when the owning Cluster is paused", func() {
		cluster := &clusterv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: namespace}, cluster)).To(Succeed())
		cluster.Spec.Paused = new(true)
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())

		cloudClientFactoryCalls := 0
		reconciler.CloudClientFactory = func(context.Context, cloud.Credentials) (cloud.Client, error) {
			cloudClientFactoryCalls++
			return fakeCloud, nil
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(cloudClientFactoryCalls).To(Equal(0))
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		expectCondition(got.Status.Conditions, clusterv1.PausedCondition, metav1.ConditionTrue, clusterv1.PausedReason)
	})

	It("does not call the cloud API when the StackitCluster has the paused annotation", func() {
		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		cloudClientFactoryCalls := 0
		reconciler.CloudClientFactory = func(context.Context, cloud.Credentials) (cloud.Client, error) {
			cloudClientFactoryCalls++
			return fakeCloud, nil
		}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		Expect(cloudClientFactoryCalls).To(Equal(0))
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		expectCondition(got.Status.Conditions, clusterv1.PausedCondition, metav1.ConditionTrue, clusterv1.PausedReason)
	})

	It("deletes the provider-managed load balancer and removes the finalizer", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.APIServerLoadBalancerID).NotTo(BeEmpty())
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1))

		Expect(k8sClient.Delete(ctx, got)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0))
		Eventually(func() bool {
			err := k8sClient.Get(ctx, stackitKey, &infrav1.StackitCluster{})
			return apierrors.IsNotFound(err)
		}).Should(BeTrue())
	})

	It("returns an error when API server load balancer deletion fails", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.APIServerLoadBalancerID).NotTo(BeEmpty())

		Expect(k8sClient.Delete(ctx, got)).To(Succeed())

		fakeCloud.FailNextDeleteLB = fmt.Errorf("delete load balancer timeout: %w", shared.ErrTransient)

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).To(HaveOccurred())
	})

	// GetNetwork is the first cloud call of the reconcile, so a hook there proves
	// the ordering rather than only the end result.
	It("persists the finalizer before the first cloud call", func() {
		var finalizersAtFirstCall []string
		fakeCloud.BeforeGetNetwork = func() {
			got := &infrav1.StackitCluster{}
			Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
			finalizersAtFirstCall = got.Finalizers
		}

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1))

		Expect(finalizersAtFirstCall).To(ContainElement(infrav1.ClusterFinalizer),
			"cloud resources were created while the API server had no finalizer to clean them up")
	})

	// Machine controllers reach credentials and project context through this
	// StackitCluster, so it has to outlive them. Cluster API orders this
	// correctly when deletion starts at the Cluster, but a namespace teardown or
	// a direct delete of this object bypasses that ordering.
	It("keeps the finalizer while Machines still exist for the cluster", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		machineName := "machine-" + clusterName
		createOwnerMachine(ctx, machineName, clusterName, "stackit-"+machineName)
		DeferCleanup(func() {
			deleteIfExists(ctx, &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: machineName, Namespace: namespace}})
		})

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1))
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())

		By("requeueing instead of tearing down shared infrastructure")
		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(deleteRequeueAfter))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement(infrav1.ClusterFinalizer),
			"the finalizer must survive while a Machine still needs the StackitCluster")
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1),
			"the load balancer must not be deleted while Machines still exist")
	})

	It("removes the finalizer once the last Machine is gone", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		machineName := "machine-" + clusterName
		createOwnerMachine(ctx, machineName, clusterName, "stackit-"+machineName)

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(deleteRequeueAfter))

		By("deleting the last Machine")
		deleteIfExists(ctx, &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: machineName, Namespace: namespace}})

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.LoadBalancerCount()).To(Equal(0))
		Eventually(func() bool {
			err := k8sClient.Get(ctx, stackitKey, &infrav1.StackitCluster{})
			return apierrors.IsNotFound(err)
		}).Should(BeTrue())
	})

	It("keeps the finalizer when load balancer deletion returns a transient error", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.APIServerLoadBalancerID).NotTo(BeEmpty())
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		fakeCloud.FailNextDeleteLB = fmt.Errorf("delete load balancer: %w", shared.ErrTransient)

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).To(HaveOccurred())
		Expect(fakeCloud.LoadBalancerCount()).To(Equal(1))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement(infrav1.ClusterFinalizer))
	})

	It("fills the target pool with the control plane machine addresses", func() {
		createControlPlaneMachine(ctx, "cp-0-"+clusterName, clusterName, "10.0.0.11")
		createControlPlaneMachine(ctx, "cp-1-"+clusterName, clusterName, "10.0.0.12")

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(fakeCloud.LoadBalancerTargetIPs(got.Status.APIServerLoadBalancerID)).To(Equal(map[string]string{
			"cp-0-" + clusterName: "10.0.0.11",
			"cp-1-" + clusterName: "10.0.0.12",
		}))
		expectCondition(got.Status.Conditions, infrav1.ClusterLoadBalancerReadyCondition, metav1.ConditionTrue, "Available")
	})

	It("keeps the bootstrap placeholder while no control plane machine has an address", func() {
		// STACKIT rejects an empty target pool.
		createControlPlaneMachine(ctx, "cp-0-"+clusterName, clusterName, "")

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(fakeCloud.LoadBalancerTargetIPs(got.Status.APIServerLoadBalancerID)).To(Equal(map[string]string{
			"capi-bootstrap-placeholder": "10.0.0.1",
		}))
	})

	It("keeps worker machines out of the target pool", func() {
		machineName := "worker-" + clusterName
		createOwnerMachine(ctx, machineName, clusterName, "stackit-"+machineName)
		DeferCleanup(func() {
			deleteIfExists(ctx, &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: machineName, Namespace: namespace}})
		})
		setMachineInternalIP(ctx, machineName, "10.0.0.11")

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(fakeCloud.LoadBalancerTargetIPs(got.Status.APIServerLoadBalancerID)).To(Equal(map[string]string{
			"capi-bootstrap-placeholder": "10.0.0.1",
		}))
	})

	It("drops a control plane machine that is being deleted from the target pool", func() {
		deleting := "cp-0-" + clusterName
		createControlPlaneMachine(ctx, deleting, clusterName, "10.0.0.11")
		createControlPlaneMachine(ctx, "cp-1-"+clusterName, clusterName, "10.0.0.12")

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		loadBalancerID := got.Status.APIServerLoadBalancerID
		Expect(fakeCloud.LoadBalancerTargetCount(loadBalancerID)).To(Equal(2))

		markMachineDeleting(ctx, deleting)

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		// The target goes before the node is drained, not after.
		Expect(fakeCloud.LoadBalancerTargetIPs(loadBalancerID)).To(Equal(map[string]string{
			"cp-1-" + clusterName: "10.0.0.12",
		}))
	})

	It("keeps the target pool when every control plane machine is being deleted", func() {
		// Cluster deletion removes the control plane before the infrastructure.
		first := "cp-0-" + clusterName
		second := "cp-1-" + clusterName
		createControlPlaneMachine(ctx, first, clusterName, "10.0.0.11")
		createControlPlaneMachine(ctx, second, clusterName, "10.0.0.12")

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		loadBalancerID := got.Status.APIServerLoadBalancerID

		markMachineDeleting(ctx, first)
		markMachineDeleting(ctx, second)

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeCloud.LoadBalancerTargetIPs(loadBalancerID)).To(Equal(map[string]string{
			first:  "10.0.0.11",
			second: "10.0.0.12",
		}), "the pool must not collapse onto the bootstrap placeholder")
	})

	It("requeues without failing the cluster when the target pool update fails", func() {
		createControlPlaneMachine(ctx, "cp-0-"+clusterName, clusterName, "10.0.0.11")
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())

		fakeCloud.FailNextSetTargets = fmt.Errorf("update target pool timeout: %w", shared.ErrTransient)
		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		expectCondition(got.Status.Conditions, infrav1.ClusterLoadBalancerReadyCondition, metav1.ConditionFalse, "LoadBalancerTargetError")
		// The machine reconciler stops while the cluster is not ready, so a
		// broken target pool must not take the cluster down with it.
		Expect(got.Status.Ready).To(BeTrue())
		expectCondition(got.Status.Conditions, infrav1.ClusterReadyCondition, metav1.ConditionTrue, "Available")
	})

	It("requeues when the first target pool update fails permanently", func() {
		// Without the requeue nothing would drive another reconcile.
		createControlPlaneMachine(ctx, "cp-0-"+clusterName, clusterName, "10.0.0.11")
		fakeCloud.FailNextSetTargets = fmt.Errorf("target pool rejected: %w", shared.ErrInvalidInput)

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		expectCondition(got.Status.Conditions, infrav1.ClusterLoadBalancerReadyCondition, metav1.ConditionFalse, "LoadBalancerTargetError")

		By("recovering on the next attempt")
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeTrue())
		Expect(fakeCloud.LoadBalancerTargetIPs(got.Status.APIServerLoadBalancerID)).To(Equal(map[string]string{
			"cp-0-" + clusterName: "10.0.0.11",
		}))
	})

	It("maps control plane Machine events to StackitCluster reconcile requests", func() {
		machineName := "cp-0-" + clusterName
		createControlPlaneMachine(ctx, machineName, clusterName, "10.0.0.11")

		machine := &clusterv1.Machine{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: namespace}, machine)).To(Succeed())
		Expect(reconciler.loadBalancerTargetsForControlPlanes(ctx, machine)).To(Equal([]reconcile.Request{request}))
	})

	It("ignores worker Machine events", func() {
		machineName := "worker-" + clusterName
		createOwnerMachine(ctx, machineName, clusterName, "stackit-"+machineName)
		DeferCleanup(func() {
			deleteIfExists(ctx, &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: machineName, Namespace: namespace}})
		})

		machine := &clusterv1.Machine{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: machineName, Namespace: namespace}, machine)).To(Succeed())
		Expect(reconciler.loadBalancerTargetsForControlPlanes(ctx, machine)).To(BeEmpty())
	})

	It("maps owning Cluster events to StackitCluster reconcile requests", func() {
		cluster := &clusterv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: namespace}, cluster)).To(Succeed())

		requests := reconciler.filterForStackitClusterResources(ctx, cluster)
		Expect(requests).To(Equal([]reconcile.Request{request}))
	})

	It("maps bastion cloud-init ConfigMap and Secret events to StackitCluster reconcile requests", func() {
		configMapName := "bastion-cloud-init-" + clusterName
		secretName := "bastion-cloud-init-secret-" + clusterName
		createCloudInitConfigMap(ctx, configMapName, namespace, "userData", "#cloud-config\n")
		createCloudInitSecret(ctx, secretName, namespace, "userData", "#cloud-config\n")

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		got.Spec.Bastion.CloudInitRef = &infrav1.StackitBastionCloudInitRef{
			Kind: "ConfigMap",
			Name: configMapName,
			Key:  "userData",
		}
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		configMap := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: namespace}, configMap)).To(Succeed())
		requests := reconciler.stackitClusterRequestsForCloudInitRef(ctx, configMap)
		Expect(requests).To(Equal([]reconcile.Request{request}))

		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion.CloudInitRef.Kind = "Secret"
		got.Spec.Bastion.CloudInitRef.Name = secretName
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, secret)).To(Succeed())
		requests = reconciler.stackitClusterRequestsForCloudInitRef(ctx, secret)
		Expect(requests).To(Equal([]reconcile.Request{request}))
	})

	It("ignores Cluster events for other infrastructure providers", func() {
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: namespace},
			Spec: clusterv1.ClusterSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: "other.infrastructure.example.com",
					Kind:     "OtherCluster",
					Name:     "other",
				},
			},
		}

		requests := reconciler.filterForStackitClusterResources(ctx, cluster)
		Expect(requests).To(BeEmpty())
	})

	It("discovers failure domains dynamically and filters out metro (-m) zones", func() {
		fakeCloud.AvailabilityZones = []string{"eu01-2", "eu01-m", "eu01-1", "eu01-3"}

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.FailureDomains).To(Equal([]clusterv1.FailureDomain{
			{Name: "eu01-1", ControlPlane: new(true), Attributes: map[string]string{"region": "eu01"}},
			{Name: "eu01-2", ControlPlane: new(true), Attributes: map[string]string{"region": "eu01"}},
			{Name: "eu01-3", ControlPlane: new(true), Attributes: map[string]string{"region": "eu01"}},
		}))
	})

	It("creates the bastion host in a single availability zone and not in metro (-m)", func() {
		fakeCloud.AvailabilityZones = []string{"eu01-m", "eu01-3", "eu01-2"}

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		got.Spec.Bastion = validBastionSpec()
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))

		Expect(fakeCloud.LastCreateServerInput.AvailabilityZone).To(Equal("eu01-2"))
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Bastion.ServerID).NotTo(BeEmpty())
	})

	It("reports an error condition when listing availability zones fails", func() {
		fakeCloud.FailNextListAZ = fmt.Errorf("cloud failure: %w", shared.ErrTransient)

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		got := &infrav1.StackitCluster{}
		Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
		Expect(got.Status.Ready).To(BeFalse())
		expectCondition(got.Status.Conditions, infrav1.ClusterReadyCondition, metav1.ConditionFalse, "AvailabilityZonesError")
	})
})

func expectBastionCloudInit(
	ctx context.Context,
	reconciler *StackitClusterReconciler,
	request reconcile.Request,
	stackitKey types.NamespacedName,
	fakeCloud *cloudfake.Client,
	kind, cloudInitName, cloudInit string,
	createCloudInit func(context.Context, string, string, string, string),
) {
	got := &infrav1.StackitCluster{}
	Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
	createCloudInit(ctx, cloudInitName, got.Namespace, "userData", cloudInit)
	got.Spec.Bastion = validBastionSpec()
	got.Spec.Bastion.CloudInitRef = &infrav1.StackitBastionCloudInitRef{
		Kind: kind,
		Name: cloudInitName,
		Key:  "userData",
	}
	Expect(k8sClient.Update(ctx, got)).To(Succeed())

	result, err := reconciler.Reconcile(ctx, request)
	Expect(err).NotTo(HaveOccurred())
	Expect(result).To(Equal(reconcile.Result{}))

	Expect(k8sClient.Get(ctx, stackitKey, got)).To(Succeed())
	Expect(got.Status.Bastion.ServerID).NotTo(BeEmpty())
	Expect(got.Status.Bastion.CloudInitHash).To(Equal(bastionCloudInitHash([]byte(cloudInit))))
	Expect(string(fakeCloud.ServerUserData(got.Status.Bastion.ServerID))).To(Equal(cloudInit))
}

func newStackitCluster(name, namespace string, lbEnabled bool) *infrav1.StackitCluster {
	return &infrav1.StackitCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: clusterv1.GroupVersion.String(),
				Kind:       "Cluster",
				Name:       name,
				UID:        types.UID("cluster-" + name),
			}},
		},
		Spec: infrav1.StackitClusterSpec{
			ProjectID: testProjectID,
			Region:    "eu01",
			CredentialsSecretRef: corev1.SecretReference{
				Name:      "stackit-credentials",
				Namespace: namespace,
			},
			Network: infrav1.StackitClusterNetworkSpec{
				ID: testNetworkID,
			},
			APIServerLoadBalancer: infrav1.StackitAPIServerLoadBalancerSpec{
				Enabled: lbEnabled,
			},
			ControlPlaneEndpoint: clusterv1.APIEndpoint{
				Host: "198.51.100.1",
				Port: 6443,
			},
		},
	}
}

func validBastionSpec() infrav1.StackitBastionSpec {
	return infrav1.StackitBastionSpec{
		Enabled:      true,
		ImageID:      testImageID,
		MachineType:  "c2i.1",
		SSHKeyName:   "cluster-api-provider-stackit",
		AllowedCIDRs: []string{"203.0.113.10/32"},
	}
}
