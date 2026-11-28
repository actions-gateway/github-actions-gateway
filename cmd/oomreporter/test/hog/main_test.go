package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNest_LeavesItsCgroupAndNamesTheRest(t *testing.T) {
	cgroupRoot = t.TempDir()
	dir, err := nest([]string{"x,task_memcg=", "kubepods.slice"})
	require.NoError(t, err)
	read := func(path ...string) string {
		data, err := os.ReadFile(filepath.Join(append([]string{cgroupRoot}, path...)...))
		require.NoError(t, err)
		return string(data)
	}
	pid := strconv.Itoa(os.Getpid())
	assert.Equal(t, pid, read("hog", "cgroup.procs"), "out of its own cgroup first")
	assert.Equal(t, "+memory", read("cgroup.subtree_control"))
	assert.Equal(t, "+memory", read("x,task_memcg=", "cgroup.subtree_control"))
	leaf := []string{"x,task_memcg=", "kubepods.slice"}
	assert.Equal(t, strconv.Itoa(32<<20), read(append(leaf, "memory.max")...))
	assert.Equal(t, "1", read(append(leaf, "memory.oom.group")...))
	assert.Equal(t, "0", read(append(leaf, "memory.swap.max")...))
	assert.Equal(t, pid, read(append(leaf, "cgroup.procs")...))
	assert.Equal(t, filepath.Join(append([]string{cgroupRoot}, leaf...)...), dir)

	_, err = nest([]string{"again"})
	assert.Error(t, err, "a second hog cgroup")
}

func TestState_SaysWhatTheCgroupHolds(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.max"), []byte("33554432\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.events"), []byte("low 0\noom 2\n"), 0o600))
	got := state(dir)
	assert.Contains(t, got, "hog: memory.max: 33554432\n")
	assert.Contains(t, got, "hog: memory.events: low 0 oom 2\n")
	assert.Contains(t, got, "hog: memory.swap.max: open ")
}

func TestParse(t *testing.T) {
	mib, err := parse([]string{"256", "x"})
	require.NoError(t, err)
	assert.Equal(t, 256, mib)
	for _, args := range [][]string{nil, {"0"}, {"many"}} {
		_, err := parse(args)
		assert.Error(t, err, "%q", args)
	}
}
