//go:build linux && arm && cgo && headless

package native

/*
#cgo LDFLAGS: -Lcgo/lib -ljknative_headless
*/
import "C"
