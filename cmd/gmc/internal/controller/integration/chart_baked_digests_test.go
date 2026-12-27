//go:build integration

package integration_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var chartImages = []string{"gmc", "agc", "proxy", "wrapper"}

// chartImageRef matches a rendered first-party image reference.
var chartImageRef = regexp.MustCompile(`ghcr\.io/actions-gateway/(gmc|agc|proxy|wrapper)@(sha256:[0-9a-f]{64})`)

// releaseDigests returns a distinct digest for each chart image of one release.
func releaseDigests(release int) map[string]string {
	digests := map[string]string{}
	for i, image := range chartImages {
		digests[image] = fmt.Sprintf("sha256:%064d", release*10+i)
	}
	return digests
}

// setDigests returns the helm flags that set every image's digest.
func setDigests(digests map[string]string) []string {
	var args []string
	for _, image := range chartImages {
		args = append(args, "--set", image+".image.digest="+digests[image])
	}
	return args
}

// clearDigests returns the flags the upgrade note gives for a release that stores digests.
func clearDigests() []string {
	return setDigests(map[string]string{"gmc": "null", "agc": "null", "proxy": "null", "wrapper": "null"})
}

// bakedChart copies the chart and bakes a release's digests into it, as publish.yml does.
func (c chartUpgrade) bakedChart(t *testing.T, digests map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "chart")
	require.NoError(t, os.CopyFS(dir, os.DirFS(c.chart)))
	args := []string{"testdata/bake-chart-digests.sh", dir}
	for _, image := range chartImages {
		args = append(args, image+".image.digest="+digests[image])
	}
	//nolint:gosec // G204: constant binary, the test's own arguments.
	out, err := exec.CommandContext(ctx, "bash", args...).CombinedOutput()
	require.NoError(t, err, string(out))
	return dir
}

// TestChart_BakedDigests verifies which images an upgrade ends on once the published chart
// carries its own digests, for the flags the upgrade notes give and the ones they warn about.
func TestChart_BakedDigests(t *testing.T) {
	up, _ := newChartUpgrade(t)
	old, current, next := releaseDigests(1), releaseDigests(2), releaseDigests(3)
	currentChart, nextChart := up.bakedChart(t, current), up.bakedChart(t, next)

	upgrade := func(t *testing.T, chart string, args ...string) (string, error) {
		t.Helper()
		return up.helm(t, append([]string{"upgrade", upgradeCheckRelease, chart}, args...)...)
	}
	// start replaces the release's stored values and puts it on the given chart.
	start := func(t *testing.T, chart string, args ...string) {
		t.Helper()
		out, err := upgrade(t, chart, append(args, "--reset-values", "--set", "certManager.enabled=false")...)
		require.NoError(t, err, out)
	}
	upgradesTo := func(t *testing.T, want map[string]string, chart string, args ...string) string {
		t.Helper()
		out, err := upgrade(t, chart, args...)
		require.NoError(t, err, out)
		manifest, err := up.helm(t, "get", "manifest", upgradeCheckRelease)
		require.NoError(t, err, manifest)
		got := map[string]string{}
		for _, ref := range chartImageRef.FindAllStringSubmatch(manifest, -1) {
			got[ref[1]] = ref[2]
		}
		assert.Equal(t, want, got)
		return out
	}
	// warnsOf requires the upgrade's notes to name exactly these images as not the chart's own.
	warnsOf := func(t *testing.T, notes string, images ...string) {
		t.Helper()
		assert.Equal(t, len(images) > 0, strings.Contains(notes, "WARNING — not this chart's own image digests"), notes)
		for _, image := range chartImages {
			clearFlag := "--set " + image + ".image.digest=null"
			assert.Equal(t, slices.Contains(images, image), strings.Contains(notes, clearFlag), "%s in:\n%s", clearFlag, notes)
		}
	}

	t.Run("stored digests outrank the chart's until they are cleared", func(t *testing.T) {
		start(t, up.chart, setDigests(old)...)
		warnsOf(t, upgradesTo(t, old, currentChart, "--reset-then-reuse-values"), chartImages...)
	})

	t.Run("clearing them once is enough for every later upgrade", func(t *testing.T) {
		start(t, up.chart, setDigests(old)...)
		warnsOf(t, upgradesTo(t, current, currentChart, append(clearDigests(), "--reset-then-reuse-values")...))
		warnsOf(t, upgradesTo(t, next, nextChart, "--reset-then-reuse-values"))
	})

	t.Run("clearing them again is refused", func(t *testing.T) {
		start(t, currentChart)
		out, err := upgrade(t, nextChart, append(clearDigests(), "--reset-then-reuse-values")...)
		require.Error(t, err, out)
		assert.Contains(t, out, "gmc.image must be pinned by digest")
	})

	t.Run("one image rolled back stays back until it is cleared", func(t *testing.T) {
		start(t, currentChart)
		mixed := map[string]string{"gmc": next["gmc"], "agc": old["agc"], "proxy": next["proxy"], "wrapper": next["wrapper"]}
		upgradesTo(t, mixed, nextChart, "--reset-then-reuse-values", "--set", "agc.image.digest="+old["agc"])
		warnsOf(t, upgradesTo(t, mixed, nextChart, "--reset-then-reuse-values"), "agc")
		upgradesTo(t, next, nextChart, "--reset-then-reuse-values", "--set", "agc.image.digest=null")
	})

	t.Run("an image from another repository draws no warning", func(t *testing.T) {
		start(t, currentChart)
		mirrored := map[string]string{"agc": current["agc"], "proxy": current["proxy"], "wrapper": current["wrapper"]}
		warnsOf(t, upgradesTo(t, mirrored, currentChart, "--reset-then-reuse-values",
			"--set", "gmc.image.repository=registry.example.com/gmc", "--set", "gmc.image.digest="+old["gmc"]))
	})

	t.Run("a dev install that runs its images by tag keeps them", func(t *testing.T) {
		start(t, up.chart, "--set", "allowFloatingImageTags=true",
			"--set", "gmc.image.repository=registry.example.com/gmc", "--set", "gmc.image.tag=dev",
			"--set", "agc.image.tag=dev",
			"--set", "proxy.image.repository=registry.example.com/proxy")
		// The wrapper is left at its defaults, so it takes the chart's own digest.
		for range 2 {
			warnsOf(t, upgradesTo(t, map[string]string{"wrapper": current["wrapper"]}, currentChart, "--reset-then-reuse-values"))
			manifest, err := up.helm(t, "get", "manifest", upgradeCheckRelease)
			require.NoError(t, err, manifest)
			assert.Contains(t, manifest, "registry.example.com/gmc:dev")
			assert.Contains(t, manifest, "ghcr.io/actions-gateway/agc:dev")
			assert.Contains(t, manifest, "registry.example.com/proxy:latest")
		}
	})

	t.Run("a digest the operator set outranks a tag", func(t *testing.T) {
		start(t, currentChart)
		mixed := map[string]string{"gmc": current["gmc"], "agc": old["agc"], "proxy": current["proxy"], "wrapper": current["wrapper"]}
		upgradesTo(t, mixed, currentChart, "--reset-then-reuse-values", "--set", "allowFloatingImageTags=true",
			"--set", "agc.image.tag=dev", "--set", "agc.image.digest="+old["agc"])
	})

	t.Run("reusing the old chart's values keeps its digests, and says so", func(t *testing.T) {
		start(t, currentChart)
		warnsOf(t, upgradesTo(t, current, nextChart, "--reuse-values"), chartImages...)
	})

	t.Run("a chart from the source tree has no digests to compare with", func(t *testing.T) {
		warnsOf(t, upgradesTo(t, old, up.chart, append(setDigests(old), "--reset-values", "--set", "certManager.enabled=false")...))
	})

	t.Run("a chart from the source tree is refused without digests", func(t *testing.T) {
		out, err := upgrade(t, up.chart, "--reset-values", "--set", "certManager.enabled=false")
		require.Error(t, err, out)
		assert.Contains(t, out, "gmc.image must be pinned by digest")
	})
}
