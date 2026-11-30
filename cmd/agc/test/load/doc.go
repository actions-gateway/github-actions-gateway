// Package load holds the in-process memory probe for the Actions Gateway
// Controller (AGC): TestScaleSetPerListenerMemory (scaleset_mem_test.go) measures
// the AGC's own cost of one live scale-set session, driving the real scale-set
// listener through scalesetMemTransport. It needs no cluster and no GitHub
// credentials.
//
// The probe is behind the `load` build tag and runs only via
// `make scaleset-mem-profile`; this untagged file is the package home. See
// cmd/agc/test/load/README.md for how to run it and read its result.
package load
