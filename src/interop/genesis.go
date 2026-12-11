package interop

import _ "embed"

// GenesisJSON is the genesis of the chain of the specs: an Ethereum chain of the Prague fork (chain id 7771), with the
// system contracts of the fork and two funded accounts (see the keys in package dockernodes). It has noSmiloPay, which
// go-ethereum ignores and go-smilo needs to be an Ethereum chain.
//
//go:embed testdata/genesis.json
var GenesisJSON []byte
