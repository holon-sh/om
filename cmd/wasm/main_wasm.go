//go:build wasip1 && wasm

package main

import "unsafe"

var (
	engine = NewEngine()
	pinned = map[uint32][]byte{}
)

//go:wasmexport om_alloc
func omAlloc(size uint32) uint32 {
	buf := make([]byte, size)
	ptr := uint32(uintptr(unsafe.Pointer(&buf[0])))
	pinned[ptr] = buf
	return ptr
}

//go:wasmexport om_free
func omFree(ptr uint32) {
	delete(pinned, ptr)
}

func writeOutput(data []byte) uint64 {
	ptr := uint32(uintptr(unsafe.Pointer(&data[0])))
	pinned[ptr] = data
	return (uint64(ptr) << 32) | uint64(len(data))
}

//go:wasmexport om_call
func omCall(ptr, length uint32) uint64 {
	return writeOutput(engine.Call(pinned[ptr][:length]))
}

//go:wasmexport om_resume
func omResume(ptr, length uint32) uint64 {
	return writeOutput(engine.Resume(pinned[ptr][:length]))
}
