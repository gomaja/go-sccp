module github.com/gomaja/go-sccp/examples

go 1.26

require (
	github.com/gomaja/go-m3ua v0.0.0-20261224170702-87d932e2b93b
	github.com/gomaja/go-pointcode v0.0.0-20261223025027-e7cf7a7d9bc4
	github.com/gomaja/go-sccp v0.0.0
	github.com/gomaja/go-sctp v0.0.0-20261224165630-d5b2b921bb5f
)

require github.com/gomaja/go-ctxsync v0.0.0-20261223062723-79a9e45dd342 // indirect

// The examples build against the library in the same commit.
replace github.com/gomaja/go-sccp => ../
