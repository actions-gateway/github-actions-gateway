package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func guardBinding(name, policy string, actions []admissionregistrationv1.ValidationAction, selector *metav1.LabelSelector) *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{oomConditionGuardLabel: "true"}},
		Spec:       admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: policy, ValidationActions: actions},
	}
	if selector != nil {
		b.Spec.MatchResources = &admissionregistrationv1.MatchResources{NamespaceSelector: selector}
	}
	return b
}

func guardPolicy(name string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func namesNamespaces(names ...string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpIn, Values: names,
	}}}
}

func TestResolveOOMRetryPolicy(t *testing.T) {
	deny := []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "team-a", Labels: map[string]string{"kubernetes.io/metadata.name": "team-a"},
	}}
	unlabelled := guardBinding("guard", "guard", deny, nil)
	unlabelled.Labels = nil

	cases := []struct {
		name string
		spec string
		objs []client.Object
		want string
	}{
		{"auto with no reporter", "Auto", nil, "AssumeContainerLimit"},
		{"unset with no reporter", "", nil, "AssumeContainerLimit"},
		{"auto under a guard of every namespace", "Auto",
			[]client.Object{guardBinding("guard", "guard", deny, nil), guardPolicy("guard")}, "UseReportedLimit"},
		{"unset under a guard of every namespace", "",
			[]client.Object{guardBinding("guard", "guard", deny, nil), guardPolicy("guard")}, "UseReportedLimit"},
		{"auto under a guard that names this namespace", "Auto",
			[]client.Object{guardBinding("guard", "guard", deny, namesNamespaces("team-b", "team-a")), guardPolicy("guard")}, "UseReportedLimit"},
		{"auto under a guard of other namespaces", "Auto",
			[]client.Object{guardBinding("guard", "guard", deny, namesNamespaces("team-b")), guardPolicy("guard")}, "AssumeContainerLimit"},
		{"auto under a guard that only warns", "Auto",
			[]client.Object{guardBinding("guard", "guard", []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn}, nil), guardPolicy("guard")}, "AssumeContainerLimit"},
		{"auto under a binding whose policy is gone", "Auto",
			[]client.Object{guardBinding("guard", "guard", deny, nil)}, "AssumeContainerLimit"},
		{"auto beside an unlabelled binding", "Auto",
			[]client.Object{unlabelled, guardPolicy("guard")}, "AssumeContainerLimit"},
		{"auto where one of two guards covers it", "Auto",
			[]client.Object{guardBinding("other", "other", deny, namesNamespaces("team-b")), guardPolicy("other"),
				guardBinding("guard", "guard", deny, namesNamespaces("team-a")), guardPolicy("guard")}, "UseReportedLimit"},
		{"assume stays assume under a guard", "AssumeContainerLimit",
			[]client.Object{guardBinding("guard", "guard", deny, nil), guardPolicy("guard")}, "AssumeContainerLimit"},
		{"use stays use with no reporter", "UseReportedLimit", nil, "UseReportedLimit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(actionsGatewayV2TestScheme(t)).
				WithObjects(append([]client.Object{tenant}, tc.objs...)...).Build()
			ag := v2Gateway("gw", "team-a", "github-app", "")
			ag.Spec.OOMRetryPolicy = tc.spec
			got, err := resolveOOMRetryPolicy(context.Background(), c, ag)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
