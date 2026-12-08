package win32

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

var procCopySid = modAdvapi32.NewProc("CopySid")
var procGetSecurityDescriptorControl = modAdvapi32.NewProc("GetSecurityDescriptorControl")

func GetSecurityDescriptorControl(secDesc uintptr) (uint16, DWORD, error) {
	var control uint16
	var revision DWORD
	r, _, err := procGetSecurityDescriptorControl.Call(
		secDesc,
		uintptr(unsafe.Pointer(&control)),
		uintptr(unsafe.Pointer(&revision)),
	)
	if r == 0 {
		return 0, 0, err
	}
	return control, revision, nil
}

func OpenProcessToken(process HANDLE, access DWORD) (HANDLE, error) {
	var token HANDLE
	r, _, err := procOpenProcessToken.Call(process, uintptr(access), uintptr(unsafe.Pointer(&token)))
	if r == 0 {
		return 0, err
	}
	return token, nil
}

func DuplicateTokenEx(existing HANDLE, access DWORD, sec *SECURITY_ATTRIBUTES, impLevel, tokenType int32) (HANDLE, error) {
	var newToken HANDLE
	r, _, err := procDuplicateTokenEx.Call(
		existing,
		uintptr(access),
		uintptr(unsafe.Pointer(sec)),
		uintptr(impLevel),
		uintptr(tokenType),
		uintptr(unsafe.Pointer(&newToken)),
	)
	if r == 0 {
		return 0, err
	}
	return newToken, nil
}

func SetTokenInformation(token HANDLE, class int32, info unsafe.Pointer, length DWORD) error {
	r, _, err := procSetTokenInformation.Call(token, uintptr(class), uintptr(info), uintptr(length))
	if r == 0 {
		return err
	}
	return nil
}

func GetTokenInformation(token HANDLE, class int32, info unsafe.Pointer, length DWORD, returnLength *DWORD) error {
	r, _, err := procGetTokenInformation.Call(token, uintptr(class), uintptr(info), uintptr(length), uintptr(unsafe.Pointer(returnLength)))
	if r == 0 {
		return err
	}
	return nil
}

func InitializeAcl(acl *ACL, length, revision DWORD) error {
	r, _, err := procInitializeAcl.Call(uintptr(unsafe.Pointer(acl)), uintptr(length), uintptr(revision))
	if r == 0 {
		return err
	}
	return nil
}

func AddMandatoryAce(acl *ACL, revision, flags, policy DWORD, label PSID) error {
	r, _, err := procAddMandatoryAce.Call(uintptr(unsafe.Pointer(acl)), uintptr(revision), uintptr(flags), uintptr(policy), label)
	if r == 0 {
		return err
	}
	return nil
}

func DeleteAce(acl *ACL, index DWORD) error {
	r, _, err := procDeleteAce.Call(uintptr(unsafe.Pointer(acl)), uintptr(index))
	if r == 0 {
		return err
	}
	return nil
}

type ACE struct {
	Header ACE_HEADER
	Mask   DWORD
	Sid    PSID
}

func FreeAcl(acl *ACL) {
	if acl != nil {
		LocalFree(uintptr(unsafe.Pointer(acl)))
	}
}

func GetAce(acl *ACL, index DWORD) (ACE, error) {
	var raw *ACCESS_ALLOWED_ACE
	r, _, err := procGetAce.Call(uintptr(unsafe.Pointer(acl)), uintptr(index), uintptr(unsafe.Pointer(&raw)))
	if r == 0 || raw == nil {
		return ACE{}, err
	}
	return ACE{
		Header: raw.Header,
		Mask:   raw.Mask,
		Sid:    uintptr(unsafe.Pointer(&raw.SidStart)),
	}, nil
}

func NewMandatoryAcl(sid PSID, inheritFlags DWORD) ([]byte, *ACL, error) {
	size := DWORD(unsafe.Sizeof(ACL{}) + unsafe.Sizeof(ACCESS_ALLOWED_ACE{}) + uintptr(GetLengthSid(sid)))
	buf := make([]byte, size+8)
	sacl := (*ACL)(unsafe.Pointer(&buf[0]))
	if err := InitializeAcl(sacl, size, ACL_REVISION); err != nil {
		return nil, nil, fmt.Errorf("InitializeAcl: %w", err)
	}
	if err := AddMandatoryAce(sacl, ACL_REVISION, inheritFlags, SYSTEM_MANDATORY_LABEL_NO_WRITE_UP, sid); err != nil {
		return nil, nil, fmt.Errorf("AddMandatoryAce: %w", err)
	}
	return buf, sacl, nil
}

func NewEmptyAcl() (ACL, error) {
	var empty ACL
	if err := InitializeAcl(&empty, DWORD(unsafe.Sizeof(empty)), ACL_REVISION); err != nil {
		return ACL{}, fmt.Errorf("InitializeAcl: %w", err)
	}
	return empty, nil
}

func FreeSid(sid PSID) {
	_, _, _ = procFreeSid.Call(sid)
}

func EqualSid(a, b PSID) bool {
	r, _, _ := procEqualSid.Call(a, b)
	return r != 0
}

func GetLengthSid(sid PSID) DWORD {
	r, _, _ := procGetLengthSid.Call(sid)
	return DWORD(r)
}

func copySidBytes(sid PSID) ([68]byte, bool) {
	var buf [68]byte
	if sid == 0 {
		return buf, false
	}
	r, _, _ := procCopySid.Call(uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])), sid)
	if r == 0 {
		return buf, false
	}
	return buf, true
}

func GetSidIdentifierAuthority(sid PSID) *SID_IDENTIFIER_AUTHORITY {
	buf, ok := copySidBytes(sid)
	if !ok {
		return nil
	}
	var auth SID_IDENTIFIER_AUTHORITY
	copy(auth.Value[:], buf[2:8])
	return &auth
}

func GetSidSubAuthorityCount(sid PSID) *uint8 {
	buf, ok := copySidBytes(sid)
	if !ok {
		return nil
	}
	count := buf[1]
	return &count
}

func GetSidSubAuthority(sid PSID, index DWORD) *DWORD {
	buf, ok := copySidBytes(sid)
	if !ok {
		return nil
	}
	if index >= DWORD(buf[1]) || 8+4*(index+1) > DWORD(len(buf)) {
		return nil
	}
	val := binary.LittleEndian.Uint32(buf[8+4*index:])
	return &val
}

func GetTokenUserSid(token HANDLE) ([]byte, PSID, error) {
	var lenBuf DWORD
	_ = GetTokenInformation(token, TokenUser, nil, 0, &lenBuf)
	if lenBuf == 0 {
		return nil, 0, errors.New("process token has no user information")
	}
	buf := make([]byte, lenBuf)
	if err := GetTokenInformation(token, TokenUser, unsafe.Pointer(&buf[0]), lenBuf, &lenBuf); err != nil {
		return nil, 0, fmt.Errorf("GetTokenInformation: %w", err)
	}
	info := (*TOKEN_USER)(unsafe.Pointer(&buf[0]))
	sidLen := GetLengthSid(info.User.Sid)
	sidData := make([]byte, sidLen)
	r, _, err := procCopySid.Call(uintptr(sidLen), uintptr(unsafe.Pointer(&sidData[0])), info.User.Sid)
	runtime.KeepAlive(buf)
	if r == 0 {
		return nil, 0, err
	}
	return sidData, uintptr(unsafe.Pointer(&sidData[0])), nil
}

// GetTokenPrimaryGroupSidString returns the string form of TokenPrimaryGroup.
func GetTokenPrimaryGroupSidString(token HANDLE) (string, error) {
	var lenBuf DWORD
	_ = GetTokenInformation(token, TokenPrimaryGroup, nil, 0, &lenBuf)
	if lenBuf == 0 {
		return "", errors.New("process token has no primary group information")
	}
	buf := make([]byte, lenBuf)
	if err := GetTokenInformation(token, TokenPrimaryGroup, unsafe.Pointer(&buf[0]), lenBuf, &lenBuf); err != nil {
		return "", fmt.Errorf("GetTokenInformation(TokenPrimaryGroup): %w", err)
	}
	info := (*TOKEN_PRIMARY_GROUP)(unsafe.Pointer(&buf[0]))
	sid, err := ConvertSidToStringSid(info.PrimaryGroup)
	runtime.KeepAlive(buf)
	return sid, err
}

// GetTokenGroupSidStrings returns the string SIDs of enabled, non-integrity,
// non-deny-only groups in TokenGroups, in token order.
func GetTokenGroupSidStrings(token HANDLE) ([]string, error) {
	var lenBuf DWORD
	_ = GetTokenInformation(token, TokenGroups, nil, 0, &lenBuf)
	if lenBuf == 0 {
		return nil, nil
	}
	buf := make([]byte, lenBuf)
	if err := GetTokenInformation(token, TokenGroups, unsafe.Pointer(&buf[0]), lenBuf, &lenBuf); err != nil {
		return nil, fmt.Errorf("GetTokenInformation(TokenGroups): %w", err)
	}
	info := (*TOKEN_GROUPS)(unsafe.Pointer(&buf[0]))
	count := int(info.GroupCount)
	if count == 0 {
		runtime.KeepAlive(buf)
		return nil, nil
	}
	entries := unsafe.Slice(&info.Groups[0], count)
	seen := make(map[string]bool, count)
	out := make([]string, 0, count)
	for _, g := range entries {
		if g.Attributes&SE_GROUP_ENABLED == 0 {
			continue
		}
		if g.Attributes&(SE_GROUP_INTEGRITY|SE_GROUP_INTEGRITY_ENABLED|SE_GROUP_USE_FOR_DENY_ONLY|SE_GROUP_LOGON_ID) != 0 {
			continue
		}
		sid, err := ConvertSidToStringSid(g.Sid)
		if err != nil || sid == "" || sid == "S-1-1-0" || seen[sid] {
			continue
		}
		seen[sid] = true
		out = append(out, sid)
	}
	runtime.KeepAlive(buf)
	return out, nil
}

// GetTokenIdentitySIDs reads the user SID, primary group SID, and distinct
// enabled supplementary group SIDs (excluding user and primary group SIDs)
// from token, or from the current process token when token is 0.
func GetTokenIdentitySIDs(token HANDLE) (userSID, primaryGroupSID string, supplementaryGroupSIDs []string, err error) {
	own := false
	if token == 0 {
		token, err = OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY)
		if err != nil {
			return "", "", nil, fmt.Errorf("opening process token: %w", err)
		}
		own = true
	}
	if own {
		defer CloseHandle(token)
	}
	sidBytes, psid, err := GetTokenUserSid(token)
	if err != nil {
		return "", "", nil, err
	}
	userSID, err = ConvertSidToStringSid(psid)
	runtime.KeepAlive(sidBytes)
	if err != nil {
		return "", "", nil, err
	}
	primaryGroupSID, err = GetTokenPrimaryGroupSidString(token)
	if err != nil {
		return "", "", nil, err
	}
	allGroups, err := GetTokenGroupSidStrings(token)
	if err != nil {
		return "", "", nil, err
	}
	for _, g := range allGroups {
		if g == userSID || g == primaryGroupSID {
			continue
		}
		supplementaryGroupSIDs = append(supplementaryGroupSIDs, g)
	}
	return userSID, primaryGroupSID, supplementaryGroupSIDs, nil
}

func GetTokenIntegrityRid(token HANDLE) (DWORD, error) {
	var buf [128]byte
	var lenBuf DWORD
	if err := GetTokenInformation(token, TokenIntegrityLevel, unsafe.Pointer(&buf[0]), DWORD(len(buf)), &lenBuf); err != nil {
		return 0, fmt.Errorf("GetTokenInformation: %w", err)
	}
	label := (*TOKEN_MANDATORY_LABEL)(unsafe.Pointer(&buf[0]))
	sid := label.Label.Sid
	count := GetSidSubAuthorityCount(sid)
	if count == nil || *count == 0 {
		runtime.KeepAlive(buf)
		return 0, errors.New("token integrity SID has no subauthorities")
	}
	lastSub := GetSidSubAuthority(sid, DWORD(*count-1))
	runtime.KeepAlive(buf)
	if lastSub == nil {
		return 0, errors.New("token integrity RID missing")
	}
	return *lastSub, nil
}

func SetTokenIntegrityLevel(token HANDLE, sid PSID) error {
	label := TOKEN_MANDATORY_LABEL{
		Label: SID_AND_ATTRIBUTES{
			Sid:        sid,
			Attributes: SE_GROUP_INTEGRITY,
		},
	}
	labelSize := DWORD(unsafe.Sizeof(label)) + GetLengthSid(sid)
	return SetTokenInformation(token, TokenIntegrityLevel, unsafe.Pointer(&label), labelSize)
}

func GetTokenIsAppContainer(token HANDLE) (bool, error) {
	var isAC DWORD
	var retLen DWORD
	if err := GetTokenInformation(token, TokenIsAppContainer, unsafe.Pointer(&isAC), DWORD(unsafe.Sizeof(isAC)), &retLen); err != nil {
		return false, err
	}
	return isAC != 0, nil
}

func ProcessElevated() (bool, error) {
	token, err := OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY)
	if err != nil {
		return false, err
	}
	defer CloseHandle(token)
	const tokenElevation = 20
	var elevated, size DWORD
	err = GetTokenInformation(token, tokenElevation, unsafe.Pointer(&elevated), DWORD(unsafe.Sizeof(elevated)), &size)
	return elevated != 0, err
}

func ConvertStringSidToSid(s string) (PSID, error) {
	sPtr := UTF16Ptr(s)
	var sid PSID
	r, _, err := procConvertStringSidToSidW.Call(uintptr(unsafe.Pointer(sPtr)), uintptr(unsafe.Pointer(&sid)))
	if r == 0 {
		return 0, err
	}
	return sid, nil
}

func ConvertSidToStringSid(sid PSID) (string, error) {
	var strPtr *uint16
	r, _, err := procConvertSidToStringSidW.Call(sid, uintptr(unsafe.Pointer(&strPtr)))
	if r == 0 {
		return "", err
	}
	defer LocalFree(uintptr(unsafe.Pointer(strPtr)))
	return UTF16ToUTF8(utf16Slice(strPtr)), nil
}

func utf16Slice(p *uint16) []uint16 {
	if p == nil {
		return nil
	}
	var res []uint16
	for cur := p; *cur != 0; cur = (*uint16)(unsafe.Add(unsafe.Pointer(cur), 2)) {
		res = append(res, *cur)
	}
	return res
}

func LocalFree(p uintptr) uintptr {
	r, _, _ := procLocalFree.Call(p)
	return r
}

func GetNamedSecurityInfo(name string, objType int32, secInfo DWORD) (owner, group PSID, dacl, sacl *ACL, secDesc uintptr, err error) {
	namePtr := UTF16Ptr(name)
	r, _, _ := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(objType),
		uintptr(secInfo),
		uintptr(unsafe.Pointer(&owner)),
		uintptr(unsafe.Pointer(&group)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&sacl)),
		uintptr(unsafe.Pointer(&secDesc)),
	)
	if r != 0 {
		return 0, 0, nil, nil, 0, syscall.Errno(r)
	}
	return owner, group, dacl, sacl, secDesc, nil
}

func SetNamedSecurityInfo(name string, objType int32, secInfo DWORD, owner, group PSID, dacl, sacl *ACL) error {
	namePtr := UTF16Ptr(name)
	r, _, _ := procSetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(objType),
		uintptr(secInfo),
		owner,
		group,
		uintptr(unsafe.Pointer(dacl)),
		uintptr(unsafe.Pointer(sacl)),
	)
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

func SetSecurityInfo(handle HANDLE, objType int32, secInfo DWORD, owner, group PSID, dacl, sacl *ACL) error {
	r, _, _ := procSetSecurityInfo.Call(
		handle,
		uintptr(objType),
		uintptr(secInfo),
		owner,
		group,
		uintptr(unsafe.Pointer(dacl)),
		uintptr(unsafe.Pointer(sacl)),
	)
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

func SetEntriesInAcl(entries []EXPLICIT_ACCESS_W, oldAcl *ACL) (*ACL, error) {
	var pEntries uintptr
	if len(entries) > 0 {
		pEntries = uintptr(unsafe.Pointer(&entries[0]))
	}
	var newAcl *ACL
	r, _, _ := procSetEntriesInAclW.Call(
		uintptr(len(entries)),
		pEntries,
		uintptr(unsafe.Pointer(oldAcl)),
		uintptr(unsafe.Pointer(&newAcl)),
	)
	if r != 0 {
		return nil, syscall.Errno(r)
	}
	return newAcl, nil
}

// AppContainer APIs
func CreateAppContainerProfile(name, displayName, description string, caps []SID_AND_ATTRIBUTES) (PSID, HRESULT) {
	namePtr := UTF16Ptr(name)
	dispPtr := UTF16Ptr(displayName)
	descPtr := UTF16Ptr(description)
	var pCaps *SID_AND_ATTRIBUTES
	if len(caps) > 0 {
		pCaps = &caps[0]
	}
	var sid PSID
	hr, _, _ := procCreateAppContainerProfile.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(dispPtr)),
		uintptr(unsafe.Pointer(descPtr)),
		uintptr(unsafe.Pointer(pCaps)),
		uintptr(len(caps)),
		uintptr(unsafe.Pointer(&sid)),
	)
	return sid, HRESULT(hr)
}

func DeriveAppContainerSidFromAppContainerName(name string) (PSID, HRESULT) {
	namePtr := UTF16Ptr(name)
	var sid PSID
	hr, _, _ := procDeriveAppContainerSidFromAppContainerName.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(&sid)),
	)
	return sid, HRESULT(hr)
}

func DeleteAppContainerProfile(name string) HRESULT {
	namePtr := UTF16Ptr(name)
	hr, _, _ := procDeleteAppContainerProfile.Call(uintptr(unsafe.Pointer(namePtr)))
	return HRESULT(hr)
}

func CreateEnvironmentBlock(token HANDLE, inherit bool) ([]uint16, error) {
	var block *uint16
	var inh uintptr
	if inherit {
		inh = 1
	}
	r, _, err := procCreateEnvironmentBlock.Call(uintptr(unsafe.Pointer(&block)), token, inh)
	if r == 0 {
		return nil, err
	}
	defer DestroyEnvironmentBlock(uintptr(unsafe.Pointer(block)))

	p := unsafe.Slice(block, 1<<20)
	length := 0
	for length+1 < len(p) && (p[length] != 0 || p[length+1] != 0) {
		length++
	}
	out := make([]uint16, length+2)
	copy(out, p[:length+2])
	return out, nil
}

func DestroyEnvironmentBlock(block uintptr) bool {
	r, _, _ := procDestroyEnvironmentBlock.Call(block)
	return r != 0
}

func NetworkIsolationGetAppContainerConfig() ([]SID_AND_ATTRIBUTES, error) {
	var count DWORD
	var pSids *SID_AND_ATTRIBUTES
	r, _, _ := procNetworkIsolationGetAppContainerConfig.Call(
		uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(&pSids)),
	)
	if r != 0 {
		return nil, syscall.Errno(r)
	}
	if count == 0 || pSids == nil {
		return nil, nil
	}
	slice := unsafe.Slice(pSids, count)
	res := make([]SID_AND_ATTRIBUTES, count)
	copy(res, slice)
	return res, nil
}

func NetworkIsolationSetAppContainerConfig(sids []SID_AND_ATTRIBUTES) error {
	var pSids *SID_AND_ATTRIBUTES
	if len(sids) > 0 {
		pSids = &sids[0]
	}
	r, _, _ := procNetworkIsolationSetAppContainerConfig.Call(
		uintptr(len(sids)),
		uintptr(unsafe.Pointer(pSids)),
	)
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

func DeriveCapabilitySidsFromName(name string) (caps []PSID, groups []PSID, err error) {
	namePtr := UTF16Ptr(name)
	var groupSids, capSids *PSID
	var groupCount, capCount DWORD
	r, _, errCall := procDeriveCapabilitySidsFromName.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(&groupSids)),
		uintptr(unsafe.Pointer(&groupCount)),
		uintptr(unsafe.Pointer(&capSids)),
		uintptr(unsafe.Pointer(&capCount)),
	)
	if r == 0 {
		return nil, nil, errCall
	}
	if capCount > 0 && capSids != nil {
		slice := unsafe.Slice(capSids, capCount)
		caps = make([]PSID, capCount)
		copy(caps, slice)
	}
	if groupCount > 0 && groupSids != nil {
		slice := unsafe.Slice(groupSids, groupCount)
		groups = make([]PSID, groupCount)
		copy(groups, slice)
	}
	return caps, groups, nil
}
