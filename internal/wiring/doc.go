// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

// Package wiring is the composition root: the one place that knows every
// adapter and every use case and connects them. The public package reads
// its options, hands them over as a [Config], and keeps only interfaces to
// what [Build] returns.
//
// The constructors of the use cases under internal/app (auth.New,
// notify.New, syncstore.New, discovery.NewResolver and retry's Policy.On)
// panic when a dependency they need is nil, naming it, instead of returning
// an error. Outside the packages' own tests they are reached only from here,
// with values this package built, so a nil is a wiring mistake that the
// first test to build a client finds, never a condition a caller of the
// public package can cause or handle: rmcloud.New refuses a nil secret store
// with an error before [Build] runs.
package wiring
