//go:build wasip1 && wasm

package main

import (
	"sync"
	"unsafe"
)

var (
	engine = NewEngine()

	pinMu  sync.Mutex
	pinned = map[uint32][]byte{}
)

//go:wasmexport om_alloc
func omAlloc(size uint32) uint32 {
	if size == 0 {
		return 0
	}
	buf := make([]byte, size)
	ptr := uint32(uintptr(unsafe.Pointer(&buf[0])))
	pinMu.Lock()
	pinned[ptr] = buf
	pinMu.Unlock()
	return ptr
}

//go:wasmexport om_free
func omFree(ptr uint32) {
	if ptr == 0 {
		return
	}
	pinMu.Lock()
	delete(pinned, ptr)
	pinMu.Unlock()
}

func readInput(ptr, length uint32) []byte {
	if length == 0 || ptr == 0 {
		return nil
	}
	src := unsafe.Slice((*byte)(unsafe.Pointer(uintptr(ptr))), length)
	cp := make([]byte, length)
	copy(cp, src)
	return cp
}

func writeOutput(data []byte) uint64 {
	if len(data) == 0 {
		return 0
	}
	ptr := uint32(uintptr(unsafe.Pointer(&data[0])))
	pinMu.Lock()
	pinned[ptr] = data
	pinMu.Unlock()
	return (uint64(ptr) << 32) | uint64(len(data))
}

//go:wasmexport om_call
func omCall(ptr, length uint32) uint64 {
	return writeOutput(engine.Call(readInput(ptr, length)))
}

//go:wasmexport om_resume
func omResume(ptr, length uint32) uint64 {
	return writeOutput(engine.Resume(readInput(ptr, length)))
}

func main() {}
