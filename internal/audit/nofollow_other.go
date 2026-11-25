//go:build !unix

package audit

// noFollow is unavailable here; NewWriter falls back to an Lstat check.
const noFollow = 0

const nonBlock = 0
