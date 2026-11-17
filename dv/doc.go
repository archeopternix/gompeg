// Package dv inspects complete native DV25 frames using the Go standard library.
// It validates DIF identifiers, PAL/NTSC system consistency and supported VAUX
// source fields. Missing source packs are distinct from contradictory packs.
// A recording can acquire source confirmation after its first frame.
//
// InspectFrame retains no bytes, changes no payload and assigns no recording
// date, year window or timezone. Compressed picture/audio contents, concealment
// flags and recording metadata remain opaque. Structural inspection does not
// establish payload integrity, decoder conformance or playback interoperability.
// The package is independent of AVI and other containers.
package dv
