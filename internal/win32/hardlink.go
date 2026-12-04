package win32

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	procCreateHardLinkW            = modKernel32.NewProc("CreateHardLinkW")
	procGetFileInformationByHandle = modKernel32.NewProc("GetFileInformationByHandle")
	procSetFileInformationByHandle = modKernel32.NewProc("SetFileInformationByHandle")
)

type BY_HANDLE_FILE_INFORMATION struct {
	FileAttributes     DWORD
	CreationTime       FILETIME
	LastAccessTime     FILETIME
	LastWriteTime      FILETIME
	VolumeSerialNumber DWORD
	FileSizeHigh       DWORD
	FileSizeLow        DWORD
	NumberOfLinks      DWORD
	FileIndexHigh      DWORD
	FileIndexLow       DWORD
}

type FILE_DISPOSITION_INFO_EX struct {
	Flags DWORD
}

// CreateHardLink creates an NTFS hardlink at linkPath pointing to existingPath.
func CreateHardLink(linkPath, existingPath string) error {
	dst := UTF16Ptr(linkPath)
	src := UTF16Ptr(existingPath)
	r, _, err := procCreateHardLinkW.Call(uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)), 0)
	if r == 0 {
		return err
	}
	return nil
}

// GetFileInformationByHandle queries volume serial and file index metadata.
func GetFileInformationByHandle(h HANDLE) (BY_HANDLE_FILE_INFORMATION, error) {
	var info BY_HANDLE_FILE_INFORMATION
	r, _, err := procGetFileInformationByHandle.Call(h, uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		return BY_HANDLE_FILE_INFORMATION{}, err
	}
	return info, nil
}

// SameFile reports whether pathA and pathB refer to the same file on the same volume,
// without following reparse points.
func SameFile(pathA, pathB string) (bool, error) {
	infoA, err := fileIdentity(pathA)
	if err != nil {
		return false, err
	}
	infoB, err := fileIdentity(pathB)
	if err != nil {
		return false, err
	}
	return infoA.VolumeSerialNumber == infoB.VolumeSerialNumber &&
		infoA.FileIndexHigh == infoB.FileIndexHigh &&
		infoA.FileIndexLow == infoB.FileIndexLow, nil
}

func fileIdentity(path string) (BY_HANDLE_FILE_INFORMATION, error) {
	h, err := CreateFile(
		path,
		0,
		FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE,
		nil,
		OPEN_EXISTING,
		FILE_FLAG_BACKUP_SEMANTICS|FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return BY_HANDLE_FILE_INFORMATION{}, err
	}
	defer CloseHandle(h)
	return GetFileInformationByHandle(h)
}

// UnlinkFile removes a file entry using FileDispositionInfoEx with POSIX semantics
// and FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE so it never clears FILE_ATTRIBUTE_READONLY
// on shared hardlinked files.
func UnlinkFile(path string) error {
	h, err := CreateFile(
		path,
		DELETE,
		FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE,
		nil,
		OPEN_EXISTING,
		FILE_FLAG_OPEN_REPARSE_POINT|FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		if err == syscall.ERROR_FILE_NOT_FOUND || err == syscall.ERROR_PATH_NOT_FOUND {
			return nil
		}
		return fmt.Errorf("opening %s to unlink: %w", path, err)
	}
	defer CloseHandle(h)

	info := FILE_DISPOSITION_INFO_EX{
		Flags: FILE_DISPOSITION_DELETE | FILE_DISPOSITION_POSIX_SEMANTICS | FILE_DISPOSITION_IGNORE_READONLY_ATTRIB,
	}
	r, _, setErr := procSetFileInformationByHandle.Call(
		h,
		uintptr(FileDispositionInfoEx),
		uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Sizeof(info)),
	)
	if r == 0 {
		return fmt.Errorf("unlinking %s: %w", path, setErr)
	}
	return nil
}
