module github.com/lightwebinc/bbox

go 1.27.2

require (
	github.com/bsv-blockchain/go-sdk v1.7.11
	github.com/lightwebinc/bcommon v0.58.1
	github.com/lightwebinc/bcommon/devkit v0.2.4
)

require (
	github.com/mrz1836/go-whatsonchain v1.4.0 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/net v0.64.0 // indirect
)

// bcommon#119 (bwallet.FromKey), unreleased: drop this replace and require
// the release that carries it before this merges.
replace github.com/lightwebinc/bcommon => github.com/lightwebinc/bcommon v0.58.2-0.20261220163604-357badca3d00
