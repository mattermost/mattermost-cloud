// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.
//

package k8s

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestApplyCiliumMetadataDenyPolicy(t *testing.T) {
	namespace := "testing"
	testClient := newTestKubeClient()
	testClient.DynamicClient = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ciliumNetworkPolicyGVR: "CiliumNetworkPolicyList"})

	getPolicy := func(t *testing.T) *unstructured.Unstructured {
		policy, err := testClient.DynamicClient.Resource(ciliumNetworkPolicyGVR).Namespace(namespace).Get(context.TODO(), DenyMetadataAccess, metav1.GetOptions{})
		require.NoError(t, err)
		return policy
	}

	getRules := func(t *testing.T) []interface{} {
		policy := getPolicy(t)
		_, found, err := unstructured.NestedMap(policy.Object, "spec")
		require.NoError(t, err)
		require.False(t, found, "rules must live in specs, not spec")
		rules, found, err := unstructured.NestedSlice(policy.Object, "specs")
		require.NoError(t, err)
		require.True(t, found)
		require.Len(t, rules, 2)
		return rules
	}

	requireMetadataDeny := func(t *testing.T, rule map[string]interface{}) {
		egressDeny, found, err := unstructured.NestedSlice(rule, "egressDeny")
		require.NoError(t, err)
		require.True(t, found)
		require.Len(t, egressDeny, 1)
		cidrs, _, err := unstructured.NestedStringSlice(egressDeny[0].(map[string]interface{}), "toCIDR")
		require.NoError(t, err)
		require.Equal(t, []string{"169.254.169.254/32"}, cidrs)
	}

	t.Run("create", func(t *testing.T) {
		require.NoError(t, testClient.ApplyCiliumMetadataDenyPolicy(namespace))
		rules := getRules(t)

		t.Run("mattermost pod rule", func(t *testing.T) {
			rule := rules[0].(map[string]interface{})

			selector, _, err := unstructured.NestedStringMap(rule, "endpointSelector", "matchLabels")
			require.NoError(t, err)
			require.Equal(t, map[string]string{"app": "mattermost"}, selector)

			ingress, found, err := unstructured.NestedSlice(rule, "ingress")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, ingress, 1)
			entities, _, err := unstructured.NestedStringSlice(ingress[0].(map[string]interface{}), "fromEntities")
			require.NoError(t, err)
			require.Equal(t, []string{"ingress"}, entities)

			egress, found, err := unstructured.NestedSlice(rule, "egress")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, egress, 1)
			egressEntities, _, err := unstructured.NestedStringSlice(egress[0].(map[string]interface{}), "toEntities")
			require.NoError(t, err)
			require.Equal(t, []string{"all"}, egressEntities)

			requireMetadataDeny(t, rule)
		})

		t.Run("namespace-wide deny rule", func(t *testing.T) {
			rule := rules[1].(map[string]interface{})

			// An empty endpointSelector selects every pod in the namespace.
			selector, found, err := unstructured.NestedMap(rule, "endpointSelector")
			require.NoError(t, err)
			require.True(t, found)
			require.Empty(t, selector)

			// Must not put the selected pods into default deny in either direction.
			egressDefaultDeny, found, err := unstructured.NestedBool(rule, "enableDefaultDeny", "egress")
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, egressDefaultDeny)
			ingressDefaultDeny, found, err := unstructured.NestedBool(rule, "enableDefaultDeny", "ingress")
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, ingressDefaultDeny)

			// Deny only: no allow rules and no ingress rules.
			for _, field := range []string{"ingress", "ingressDeny", "egress"} {
				_, found, err = unstructured.NestedFieldNoCopy(rule, field)
				require.NoError(t, err)
				require.False(t, found, field)
			}

			requireMetadataDeny(t, rule)
		})
	})

	t.Run("update policy created by an older version", func(t *testing.T) {
		existing := getPolicy(t)
		unstructured.RemoveNestedField(existing.Object, "specs")
		require.NoError(t, unstructured.SetNestedField(existing.Object, map[string]interface{}{
			"endpointSelector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"app": "mattermost"},
			},
			"egressDeny": []interface{}{
				map[string]interface{}{"toCIDR": []interface{}{"169.254.169.254/32"}},
			},
		}, "spec"))
		_, err := testClient.DynamicClient.Resource(ciliumNetworkPolicyGVR).Namespace(namespace).Update(context.TODO(), existing, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.NoError(t, testClient.ApplyCiliumMetadataDenyPolicy(namespace))
		getRules(t)
	})
}
