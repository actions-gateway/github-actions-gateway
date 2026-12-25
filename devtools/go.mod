module github.com/actions-gateway/github-actions-gateway/devtools

go 1.27.5

require (
	github.com/prometheus/prometheus v0.317.0
	github.com/yuin/goldmark v1.8.8
	golang.org/x/tools v0.53.0
	gopkg.in/yaml.v3 v3.0.1
	mvdan.cc/sh/v3 v3.15.0
)

require (
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dennwc/varint v1.0.0 // indirect
	github.com/grafana/regexp v0.0.0-20261125153703-2a302228d4e4 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.22.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// Lets Dependabot update this module; the path must not exist. See
// docs/development/go-workspaces.md § Why tools/go.mod carries a placeholder replace.
replace dependabot.invalid/skip-vendor => ./skip-vendor
