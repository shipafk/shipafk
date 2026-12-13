package conpty

import (
	"testing"
	"unsafe"
)

// Values from the Windows SDK (winbase.h); x/sys/windows only builds on Windows.
const (
	sdkAttrPseudoConsole = 0x00020016 // PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE
	sdkAttrJobList       = 0x0002000D // PROC_THREAD_ATTRIBUTE_JOB_LIST
)

func TestF09_A3_startAttrsGolden(t *testing.T) {
	hpc, job := uintptr(0x1234), uintptr(0x5678)
	got := startAttrs(&hpc, &job)
	if len(got) != 2 {
		t.Fatalf("startAttrs gave %d attributes, want 2", len(got))
	}
	handle := unsafe.Sizeof(uintptr(0))

	// The pseudo console attribute carries the HPCON value itself, not its address.
	pc := got[0]
	if pc.id != sdkAttrPseudoConsole || uintptr(pc.value) != hpc || pc.size != handle {
		t.Errorf("pseudo console attribute = {%#x %#x %d}, want {%#x %#x %d}",
			pc.id, uintptr(pc.value), pc.size, sdkAttrPseudoConsole, hpc, handle)
	}

	// The job list carries the address of one job handle.
	jl := got[1]
	if jl.id != sdkAttrJobList || jl.value != unsafe.Pointer(&job) || jl.size != handle {
		t.Errorf("job list attribute = {%#x %p %d}, want {%#x %p %d}",
			jl.id, jl.value, jl.size, sdkAttrJobList, &job, handle)
	}
}
