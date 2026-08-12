//go:build csvscale

package tests

import "testing"

// The full IMP-T05 requirement: 50 000 rows in under 10 minutes with the worker
// under 512 MB.
//
// It is behind a build tag rather than in the default suite because it takes
// minutes against a containerised Postgres and would dominate every run:
//
//	go test -tags csvscale ./tests/ -run TestCSV_IMP_T05_Scale -timeout 30m
//
// It is the SAME code path as the 5 000-row test in the default suite, with the
// row count and the ceiling raised to the requirement's own numbers. The default
// test is not a shrunken stand-in for this one — it is the same assertions at a
// size that fits a normal run, and this is the one that answers the requirement.
//
// It runs in UPDATE mode (preseed = true) for a reason worth stating: the
// largest shipped plan caps an organization at 10 000 products, so a 50 000-row
// CREATE is not a reachable state in this product — the up-front quota check
// refuses it at admission with 402, which is correct behaviour and is covered by
// IMP-T07. Every part of the pipeline this test exists to measure — the S3
// stream, the 64 KiB buffer, the reused csv record, the 100 batch transactions,
// the progress writes, the resume pointer — is identical in both modes. Only
// which branch of `xmax = 0` each row takes differs.
func TestCSV_IMP_T05_Scale(t *testing.T) {
	// 448 MiB is the worker's soft memory ceiling against the 512 MB target,
	// and this job is supposed to hold about 10 MiB steady.
	runBulkImport(t, 50_000, 448<<20, true)
}
