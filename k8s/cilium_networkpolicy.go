// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package k8s

import (
	"context"

	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var ciliumNetworkPolicyGVR = schema.GroupVersionResource{
	Group:    "cilium.io",
	Version:  "v2",
	Resource: "ciliumnetworkpolicies",
}

// metadataServiceCIDR is the AWS instance metadata service address.
const metadataServiceCIDR = "169.254.169.254/32"

// ApplyCiliumMetadataDenyPolicy creates or updates a CiliumNetworkPolicy in the given
// namespace that blocks every pod in the namespace from reaching the AWS instance metadata
// service. Used on Cilium clusters instead of the standard NetworkPolicy, which has
// policyTypes:[Egress] and causes Cilium to default-deny all egress including DNS.
//
// The policy holds two rules:
//   - Mattermost pods: allow the Cilium Gateway in on 8065, allow all egress, deny the
//     metadata service.
//   - Every pod in the namespace (Mattermost pods, the operator's update-check Job, backup
//     and restore Jobs, and anything added later): deny the metadata service only, with
//     default deny disabled in both directions so these pods keep all other traffic.
func (kc *KubeClient) ApplyCiliumMetadataDenyPolicy(namespace string) error {
	policy := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "cilium.io/v2",
			"kind":       "CiliumNetworkPolicy",
			"metadata": map[string]interface{}{
				"name":      DenyMetadataAccess,
				"namespace": namespace,
			},
			"specs": []interface{}{
				ciliumMattermostPodRule(),
				ciliumNamespaceMetadataDenyRule(),
			},
		},
	}

	ctx := context.TODO()
	client := kc.DynamicClient.Resource(ciliumNetworkPolicyGVR).Namespace(namespace)

	existing, err := client.Get(ctx, DenyMetadataAccess, metav1.GetOptions{})
	if err != nil && k8sErrors.IsNotFound(err) {
		_, err = client.Create(ctx, policy, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}

	policy.SetResourceVersion(existing.GetResourceVersion())
	_, err = client.Update(ctx, policy, metav1.UpdateOptions{})
	return err
}

func metadataServiceEgressDeny() []interface{} {
	return []interface{}{
		map[string]interface{}{
			"toCIDR": []interface{}{metadataServiceCIDR},
		},
	}
}

// ciliumMattermostPodRule is the rule for the Mattermost server pods.
func ciliumMattermostPodRule() map[string]interface{} {
	return map[string]interface{}{
		"endpointSelector": map[string]interface{}{
			"matchLabels": map[string]interface{}{
				"app": "mattermost",
			},
		},
		// Cilium changes enforcement mode for an endpoint when any
		// CiliumNetworkPolicy applies to it, even egress-only ones.
		// Explicitly allow the Cilium Gateway to reach Mattermost on port
		// 8065. Gateway traffic is proxied by the Cilium agent's Envoy and
		// carries the reserved "ingress" identity rather than a pod
		// identity. Allowing only that entity keeps other workloads from
		// connecting to Mattermost directly; Cilium adds allow rules
		// together, so a wider entity such as "cluster" would bypass the
		// namespace isolation in the standard NetworkPolicies.
		"ingress": []interface{}{
			map[string]interface{}{
				"fromEntities": []interface{}{"ingress"},
				"toPorts": []interface{}{
					map[string]interface{}{
						"ports": []interface{}{
							map[string]interface{}{
								"port":     "8065",
								"protocol": "TCP",
							},
						},
					},
				},
			},
		},
		// Allow all egress so Cilium does not default-deny in-cluster
		// traffic (DNS, PgBouncer, etc.) when this policy is applied.
		"egress": []interface{}{
			map[string]interface{}{
				"toEntities": []interface{}{"all"},
			},
		},
		// Explicitly deny the AWS instance metadata service.
		// egressDeny takes precedence over egress allow rules in Cilium.
		"egressDeny": metadataServiceEgressDeny(),
	}
}

// ciliumNamespaceMetadataDenyRule denies the metadata service to every pod in the
// namespace. A rule that only has egressDeny still turns on egress default deny for the
// pods it selects unless enableDefaultDeny says otherwise, so both directions are set to
// false: the rule must add the deny and nothing else. Pods that other rules put into
// default deny (the Mattermost pods above) keep that behavior.
func ciliumNamespaceMetadataDenyRule() map[string]interface{} {
	return map[string]interface{}{
		"endpointSelector": map[string]interface{}{},
		"enableDefaultDeny": map[string]interface{}{
			"egress":  false,
			"ingress": false,
		},
		"egressDeny": metadataServiceEgressDeny(),
	}
}
