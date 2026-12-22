// Package sqlfiles embeds the reviewed SQL scripts of this directory so the
// setup code applies exactly what is checked in.
package sqlfiles

import _ "embed"

// Role and view names created by BrainRO.
const (
	ReadOnlyRole   = "artex_brain_ro"
	ReadOnlySchema = "brain_ro"
)

// BrainRO creates or updates the read-only role and the brain_ro views.
//
//go:embed brain_ro.sql
var BrainRO string

// BrainRODrop removes the read-only role and the brain_ro schema.
//
//go:embed brain_ro_drop.sql
var BrainRODrop string
