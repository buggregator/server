package mcptap

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tie makes the program and all it starts end with us, however we end: we are
// in a job that Windows ends with our handle on it. The program is born in it,
// so nothing it starts at once can slip out.
func tie(*exec.Cmd) (release func()) {
	none := func() {}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return none
	}
	limit := func(flags uint32) error {
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = flags
		_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
		return err
	}
	const leave = windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK // who asks to be started outside, may
	if limit(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE|leave) != nil || windows.AssignProcessToJobObject(job, windows.CurrentProcess()) != nil {
		_ = windows.CloseHandle(job)
		return none
	}
	// The program ended by itself: what it left running stays, as without us, and
	// our own exit code is not that of a killed job.
	return func() { _ = limit(leave) }
}
