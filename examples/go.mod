module github.com/gomaja/go-sccp/examples

go 1.26

require (
	github.com/gomaja/go-m3ua v0.0.0-20261223070439-ed54c7e63c39
	github.com/gomaja/go-pointcode v0.0.0-20261223025027-e7cf7a7d9bc4
	github.com/gomaja/go-sccp v0.0.0
	github.com/gomaja/go-sctp v0.0.0-20261223064617-7f657bb482d7
)

require github.com/gomaja/go-ctxsync v0.0.0-20261223062723-79a9e45dd342 // indirect

// The examples build against the library in the same commit.
replace github.com/gomaja/go-sccp => ../
