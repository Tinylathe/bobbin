package main

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                  = syscall.NewLazyDLL("kernel32.dll")
	getDiskFreeSpace          = kernel32.NewProc("GetDiskFreeSpaceExW")
	getConsoleProcessList     = kernel32.NewProc("GetConsoleProcessList")
	createJobObject           = kernel32.NewProc("CreateJobObjectW")
	setInformationJobObject   = kernel32.NewProc("SetInformationJobObject")
	queryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
	assignProcessToJobObject  = kernel32.NewProc("AssignProcessToJobObject")
	terminateJobObject        = kernel32.NewProc("TerminateJobObject")
)

// runTree runs a program inside a Windows job object. Everything the program starts belongs to the
// job too, so all of it stops when the context ends, and also when Bobbin itself is closed or
// crashes: Windows ends a job when its last handle goes away.
func runTree(cmd *exec.Cmd) error {
	// A group of its own keeps Ctrl+C in the console away from the program. Bobbin stops it itself.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	job, err := newJob()
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(job)
	var inJob atomic.Bool
	cmd.Cancel = func() error {
		if inJob.Load() {
			terminateJobObject.Call(uintptr(job), 1)
			return nil
		}
		return cmd.Process.Kill()
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := addToJob(job, cmd.Process.Pid); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return err
	}
	inJob.Store(true)
	err = cmd.Wait()
	// Whatever outlived the program would keep its files open, and Windows does not delete open files.
	terminateJobObject.Call(uintptr(job), 1)
	for end := time.Now().Add(3 * time.Second); processesInJob(job) > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

func newJob() (syscall.Handle, error) {
	h, _, err := createJobObject.Call(0, 0)
	if h == 0 {
		return 0, fmt.Errorf("CreateJobObject: %w", err)
	}
	// JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var limit struct {
		processTime, jobTime   int64
		flags                  uint32
		minSet, maxSet         uintptr
		active                 uint32
		affinity               uintptr
		priority, scheduling   uint32
		io                     [6]uint64
		processMem, jobMem     uintptr
		peakProcess, peakInJob uintptr
	}
	limit.flags = 0x2000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	const extendedLimits = 9
	if ok, _, err := setInformationJobObject.Call(h, extendedLimits, uintptr(unsafe.Pointer(&limit)), unsafe.Sizeof(limit)); ok == 0 {
		syscall.CloseHandle(syscall.Handle(h))
		return 0, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return syscall.Handle(h), nil
}

func addToJob(job syscall.Handle, pid int) error {
	const setQuota = 0x0100
	p, err := syscall.OpenProcess(setQuota|syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("OpenProcess: %w", err)
	}
	defer syscall.CloseHandle(p)
	if ok, _, err := assignProcessToJobObject.Call(uintptr(job), uintptr(p)); ok == 0 {
		return fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	return nil
}

func processesInJob(job syscall.Handle) uint32 {
	// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
	var info struct {
		times                             [4]int64
		faults, total, active, terminated uint32
	}
	const basicAccounting = 1
	queryInformationJobObject.Call(uintptr(job), basicAccounting, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), 0)
	return info.active
}

// refreshPath adds the search path that a new window would get. Programs that are already open, such
// as the desktop, may not have heard of what was installed a minute ago.
func refreshPath() {
	fresh := userPath()
	if fresh == "" {
		return
	}
	fresh = regexp.MustCompile(`%[^%;]+%`).ReplaceAllStringFunc(fresh, func(v string) string {
		if value, ok := os.LookupEnv(strings.Trim(v, "%")); ok {
			return value
		}
		return v
	})
	os.Setenv("PATH", os.Getenv("PATH")+";"+fresh)
}

func userPath() string {
	key, name := syscall.StringToUTF16Ptr("Environment"), syscall.StringToUTF16Ptr("Path")
	var h syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, key, 0, syscall.KEY_READ, &h) != nil {
		return ""
	}
	defer syscall.RegCloseKey(h)
	var kind, size uint32
	if syscall.RegQueryValueEx(h, name, nil, &kind, nil, &size) != nil || size < 2 || (kind != syscall.REG_SZ && kind != syscall.REG_EXPAND_SZ) {
		return ""
	}
	text := make([]uint16, size/2+1)
	size = uint32(len(text)-1) * 2
	if syscall.RegQueryValueEx(h, name, nil, &kind, (*byte)(unsafe.Pointer(&text[0])), &size) != nil {
		return ""
	}
	return syscall.UTF16ToString(text)
}

// ownWindow reports whether Bobbin was started with a double click: then its console holds no other program.
func ownWindow() bool {
	var ids [2]uint32
	n, _, _ := getConsoleProcessList.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	return n == 1
}

// openPage shows Bobbin in the usual browser.
func openPage(url string) {
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func freeBytes(path string) (int64, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	ok, _, err := getDiskFreeSpace.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), 0, 0)
	if ok == 0 {
		return 0, err
	}
	return int64(free), nil
}

// lockFile holds a file until unlock is called or the program ends. Nobody else can open it meanwhile.
func lockFile(path string) (unlock func(), err error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return func() { syscall.CloseHandle(h) }, nil
}
