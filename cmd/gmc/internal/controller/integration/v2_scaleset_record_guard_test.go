//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const scaleSetRecordGuardManifestPath = "../../../config/admission-policy/scaleset-record-guard.yaml"

// clientAs returns a client acting as username with every permission, so that only
// admission can refuse it.
func clientAs(t *testing.T, username string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(testEnv.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:masters"}}
	c, err := client.New(cfg, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	return c
}

// installScaleSetRecordGuard applies the policy and its binding, which are left in place
// for other tests, and waits until ns shows them enforced.
func installScaleSetRecordGuard(t *testing.T, ns string) {
	t.Helper()
	f, err := os.Open(scaleSetRecordGuardManifestPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(u); err == io.EOF {
			break
		} else if err != nil {
			require.NoError(t, err)
		}
		if len(u.Object) == 0 {
			continue
		}
		if err := k8sClient.Create(ctx, u); err != nil && !apierrors.IsAlreadyExists(err) {
			require.NoError(t, err)
		}
	}
	probe := newScaleSetRunnerSet("guard-probe", ns, "gw-guard-probe", "guard-probe-"+ns)
	require.NoError(t, k8sClient.Create(ctx, probe))
	// A new name each time: one stored before the policy took effect may be written again.
	attempt := 0
	require.Eventually(t, func() bool {
		attempt++
		return apierrors.IsForbidden(writeRecords(k8sClient, probe, []v2.ScaleSetRecord{{
			Name: fmt.Sprintf("never-its-label-%d", attempt), GitHubURL: "https://github.com/acme", GatewayUID: "g", RunnerSetUID: "r",
		}}))
	}, 30*time.Second, 100*time.Millisecond, "the policy must be enforced")
	require.NoError(t, k8sClient.Delete(ctx, probe))
}

// writeRecords replaces rs's stored entries as c, leaving the rest of its status alone.
func writeRecords(c client.Client, rs *v2.RunnerSet, records []v2.ScaleSetRecord) error {
	if records == nil {
		records = []v2.ScaleSetRecord{}
	}
	body, err := json.Marshal(map[string]any{"status": map[string]any{"scaleSets": records}})
	if err != nil {
		return err
	}
	return c.Status().Patch(ctx, rs.DeepCopy(), client.RawPatch(types.MergePatchType, body))
}

// TestScaleSetRecordGuard drives every kind of status.scaleSets write through the
// apiserver as each identity. Each step's writes that are admitted leave the entries the
// next step starts from.
func TestScaleSetRecordGuard(t *testing.T) {
	const ns = "v2-record-guard"
	createNamespace(t, ns)
	installScaleSetRecordGuard(t, ns)

	agc := clientAs(t, "system:serviceaccount:"+ns+":gw-agc")
	otherAGC := clientAs(t, "system:serviceaccount:"+ns+":other-agc")
	foreignAGC := clientAs(t, "system:serviceaccount:elsewhere:gw-agc")
	tenant := clientAs(t, "alice")

	rs := newScaleSetRunnerSet("set", ns, "gw", "ci")
	rs.Finalizers = []string{"example.com/hold"}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() {
		_ = k8sClient.Delete(context.Background(), rs)
		_ = k8sClient.Patch(context.Background(), rs, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
	})

	allow := func(name string, c client.Client, records ...v2.ScaleSetRecord) {
		t.Helper()
		require.NoError(t, writeRecords(c, rs, records), name)
	}
	deny := func(name string, c client.Client, records ...v2.ScaleSetRecord) {
		t.Helper()
		err := writeRecords(c, rs, records)
		require.True(t, apierrors.IsForbidden(err), "%s: want Forbidden, got %v", name, err)
		require.ErrorContains(t, err, "scaleset-record-guard", name)
	}
	with := func(rec v2.ScaleSetRecord, mut func(*v2.ScaleSetRecord)) v2.ScaleSetRecord {
		mut(&rec)
		return rec
	}

	ci := v2.ScaleSetRecord{Name: "ci", GitHubURL: "https://github.com/acme", GatewayUID: "g1", RunnerSetUID: "r1"}
	deny("a tenant adds the current name", tenant, ci)
	deny("a tenant adds the current name on another organization", tenant,
		with(ci, func(r *v2.ScaleSetRecord) { r.GitHubURL = "https://github.com/victim" }))
	deny("another gateway's AGC adds it", otherAGC, ci)
	deny("the same ServiceAccount name in another namespace adds it", foreignAGC, ci)
	deny("the AGC adds a name the spec never had", agc, with(ci, func(r *v2.ScaleSetRecord) { r.Name = "victim" }))
	allow("the AGC records the live name", agc, ci)
	ci.ID = 29
	allow("the AGC adds the id", agc, ci)

	require.NoError(t, k8sClient.Patch(ctx, rs.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"spec":{"runnerLabels":["ci-large"]}}`))))
	large := with(ci, func(r *v2.ScaleSetRecord) { r.Name, r.ID = "ci-large", 31 })
	since := metav1.NewTime(time.Now().Truncate(time.Second))
	deadline := metav1.NewTime(since.Add(24 * time.Hour))
	old := with(ci, func(r *v2.ScaleSetRecord) {
		r.RetiringSince, r.Deadline, r.DrainTimeout = &since, &deadline, &metav1.Duration{Duration: 24 * time.Hour}
	})
	allow("the AGC adds the new name and retires the old in one write", agc, large, old)
	later := func(rec v2.ScaleSetRecord, by time.Duration) v2.ScaleSetRecord {
		d := metav1.NewTime(rec.Deadline.Add(by))
		rec.Deadline = &d
		return rec
	}
	deny("a tenant moves the deadline later", tenant, large, later(old, time.Hour))
	old = later(old, time.Hour)
	allow("the AGC moves it later", agc, large, old)
	deny("a tenant marks the live entry retiring", tenant,
		with(large, func(r *v2.ScaleSetRecord) { r.RetiringSince, r.Deadline = &since, &deadline }), old)

	// Every field, by name, so one added to ScaleSetRecord and left out of the policy
	// fails here. deadline has a direction and is covered above.
	typ := reflect.TypeOf(v2.ScaleSetRecord{})
	for i := range typ.NumField() {
		field := typ.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		changed := old
		target := reflect.ValueOf(&changed).Elem().Field(i)
		target.Set(differentValue(t, target))
		if name != "deadline" {
			deny("a tenant changes "+name, tenant, large, changed)
		}
		if strings.Contains(field.Tag.Get("json"), "omitempty") {
			cleared := old
			reflect.ValueOf(&cleared).Elem().Field(i).SetZero()
			deny("a tenant clears "+name, tenant, large, cleared)
			deny("a tenant sets "+name+" on an entry without it", tenant,
				func() v2.ScaleSetRecord {
					set := large
					reflect.ValueOf(&set).Elem().Field(i).Set(target)
					return set
				}(), old)
		}
	}

	forward := later(old, -2*time.Hour)
	allow("a tenant brings the deadline forward", tenant, large, forward)
	deny("a tenant moves it back out", tenant, large, old)
	allow("a tenant removes the retiring entry", tenant, large)
	deny("a tenant puts it back", tenant, large, forward)
	deny("the AGC puts it back", agc, large, forward)
	require.NoError(t, tenant.Status().Patch(ctx, rs.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"status":{"activeJobs":3}}`))), "other status fields are not guarded")

	require.NoError(t, k8sClient.Delete(ctx, rs.DeepCopy()))
	allow("a tenant clears the record of a set being deleted", tenant)
	var got v2.RunnerSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(rs), &got))
	assert.Empty(t, got.Status.ScaleSets)
}

// differentValue returns a non-zero value of v's type that differs from v.
func differentValue(t *testing.T, v reflect.Value) reflect.Value {
	t.Helper()
	switch cur := v.Interface().(type) {
	case *metav1.Time:
		other := metav1.NewTime(cur.Add(-time.Hour))
		return reflect.ValueOf(&other)
	case *metav1.Duration:
		return reflect.ValueOf(&metav1.Duration{Duration: cur.Duration + time.Hour})
	}
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(v.String() + "-other").Convert(v.Type())
	case reflect.Int64:
		return reflect.ValueOf(v.Int() + 1)
	default:
		t.Fatalf("no test value for a ScaleSetRecord field of type %s; add one here and compare the field in the policy", v.Type())
		return reflect.Value{}
	}
}

// TestV2_ScaleSetHeldName_RenameWithNoAGC: a rename stored while no AGC runs still
// refuses the old name to another tenant, and the gateway's deletion frees it.
func TestV2_ScaleSetHeldName_RenameWithNoAGC(t *testing.T) {
	const (
		nsA  = "v2-held-a"
		nsB  = "v2-held-b"
		acme = "https://github.com/acme-held-record"
	)
	createNamespace(t, nsA)
	createNamespace(t, nsB)
	gwA, gwB := ghesAdmissionGateway("gw", nsA, acme, ""), ghesAdmissionGateway("gw", nsB, acme, "")
	rs := newScaleSetRunnerSet("holder", nsA, "gw", "ci")
	for _, obj := range []client.Object{gwA, gwB, rs} {
		require.NoError(t, k8sClient.Create(ctx, obj))
		t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), obj)) })
	}
	agc := clientAs(t, "system:serviceaccount:"+nsA+":gw-agc")
	require.NoError(t, writeRecords(agc, rs, []v2.ScaleSetRecord{{
		Name: "ci", GitHubURL: acme, GatewayUID: gwA.UID, RunnerSetUID: rs.UID, ID: 29,
	}}))
	require.NoError(t, k8sClient.Patch(ctx, rs.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"spec":{"runnerLabels":["ci-large"]}}`))))

	taker := newScaleSetRunnerSet("taker", nsB, "gw", "ci")
	err := k8sClient.Create(ctx, taker)
	require.ErrorContains(t, err, "is being retired")
	assert.NotContains(t, err.Error(), nsA)

	require.NoError(t, k8sClient.Create(ctx, newScaleSetRunnerSet("sibling", nsA, "gw", "ci")),
		"another set of the same gateway may take the name")
	t.Cleanup(func() {
		_ = k8sClient.Delete(context.Background(), newScaleSetRunnerSet("sibling", nsA, "gw", "ci"))
	})
	require.NoError(t, k8sClient.Delete(ctx, newScaleSetRunnerSet("sibling", nsA, "gw", "ci")))

	require.NoError(t, k8sClient.Delete(ctx, gwA))
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(gwA), &v2.ActionsGateway{}))
	}, 10*time.Second, 100*time.Millisecond)
	require.NoError(t, k8sClient.Create(ctx, taker), "an entry whose clock never started goes with its gateway")
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), taker)) })
}
