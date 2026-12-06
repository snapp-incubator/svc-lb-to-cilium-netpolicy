/*
Copyright 2023.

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

package controller

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/snapp-incubator/svc-lb-to-cilium-netpolicy/internal/config"
	"github.com/snapp-incubator/svc-lb-to-cilium-netpolicy/internal/consts"
)

func TestReconcileWithCNPCreationDisabled(t *testing.T) {
	g := gomega.NewWithT(t)
	originalConfig := *config.GetConfig()
	t.Cleanup(func() { *config.GetConfig() = originalConfig })

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	g.Expect(os.WriteFile(configPath, []byte(`controller:
  disableCNPCreation: true
  exclude:
    namespaceSelector:
      matchLabels: []
      matchNames: []
`), 0600)).To(gomega.Succeed())
	g.Expect(config.InitializeConfig(configPath)).To(gomega.Succeed())
	g.Expect(config.GetConfig().Controller.DisableCNPCreation).To(gomega.BeTrue())

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(gomega.Succeed())
	g.Expect(ciliumv2.AddToScheme(scheme)).To(gomega.Succeed())

	for _, test := range []struct {
		name          string
		serviceType   corev1.ServiceType
		hasPolicy     bool
		hasFinalizer  bool
		isDeleting    bool
		wantPolicy    bool
		wantFinalizer bool
	}{
		{
			name:        "skips creation for a new Service",
			serviceType: corev1.ServiceTypeLoadBalancer,
		},
		{
			name:         "removes the finalizer when the policy is missing",
			serviceType:  corev1.ServiceTypeLoadBalancer,
			hasFinalizer: true,
		},
		{
			name:          "updates an existing policy and keeps the finalizer",
			serviceType:   corev1.ServiceTypeLoadBalancer,
			hasPolicy:     true,
			hasFinalizer:  true,
			wantPolicy:    true,
			wantFinalizer: true,
		},
		{
			name:         "deletes the policy and removes the finalizer after a type change",
			serviceType:  corev1.ServiceTypeClusterIP,
			hasPolicy:    true,
			hasFinalizer: true,
		},
		{
			name:         "deletes the policy and removes the finalizer during Service deletion",
			serviceType:  corev1.ServiceTypeLoadBalancer,
			hasPolicy:    true,
			hasFinalizer: true,
			isDeleting:   true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			ctx := context.Background()
			const otherFinalizer = "example.com/other-finalizer"
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "example",
					Namespace:  "default",
					UID:        "service-uid",
					Finalizers: []string{otherFinalizer},
				},
				Spec: corev1.ServiceSpec{
					Type:     test.serviceType,
					Selector: map[string]string{"app": "example"},
				},
			}
			if test.hasFinalizer {
				controllerutil.AddFinalizer(service, consts.ServiceFinalizerString)
			}
			if test.isDeleting {
				deletionTime := metav1.Now()
				service.DeletionTimestamp = &deletionTime
			}

			reconciler := &ReconcilerExtended{
				cacheLock: &sync.Mutex{},
				namespaceExclusionCache: map[string]map[namespaceExclusionReason]empty{
					service.Namespace: {},
				},
				scheme:  scheme,
				service: service,
			}
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service)
			if test.hasPolicy {
				policy, err := reconciler.buildCNP()
				g.Expect(err).NotTo(gomega.HaveOccurred())
				policy.Annotations = nil
				g.Expect(controllerutil.SetControllerReference(service, policy, scheme)).To(gomega.Succeed())
				clientBuilder.WithObjects(policy)
			}
			reconciler.Client = clientBuilder.Build()

			key := client.ObjectKeyFromObject(service)
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(result).To(gomega.Equal(ctrl.Result{}))

			g.Expect(reconciler.Get(ctx, key, service)).To(gomega.Succeed())
			g.Expect(service.Finalizers).To(gomega.ContainElement(otherFinalizer))
			g.Expect(controllerutil.ContainsFinalizer(service, consts.ServiceFinalizerString)).To(gomega.Equal(test.wantFinalizer))

			policy := &ciliumv2.CiliumNetworkPolicy{}
			err = reconciler.Get(ctx, key, policy)
			if test.wantPolicy {
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(policy.Annotations).To(gomega.Equal(controllerAnnotationsMap))
			} else {
				g.Expect(apierrors.IsNotFound(err)).To(gomega.BeTrue(), "policy lookup returned %v", err)
			}
		})
	}
}
