package tun

import (
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/metacubex/sing-tun/internal/winipcfg"
	"github.com/metacubex/sing-tun/internal/wintun"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Earlier versions, up to 1.0.43 under the desktop client, created devices in a
// namespace of their own. New no longer does, but a machine upgrading from them can
// still hold such a device, so migrateLegacyWindowsAdapter has to recognise it.
const legacyWindowsTunnelType = "Mihomo Optimized"

var (
	windowsNetworkClass = windows.GUID{Data1: 0x4d36e972, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}
	windowsWintunName   = windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0x3361c968, Data2: 0x2f2e, Data3: 0x4660, Data4: [8]byte{0xb4, 0x7e, 0x69, 0x9c, 0xdc, 0x4c, 0x32, 0xb9}}, PID: 3}
)

// The migration claims the original product GUID under its current native
// alias, which Wintun may have changed after a namespace switch.
func createWindowsProductAdapter(name string, expected windows.GUID) (windowsAdapter, error) {
	adapter, err := wintun.CreateAdapter(name, legacyWindowsTunnelType, &expected)
	if err != nil {
		return nil, err
	}
	return verifyCreatedWindowsProductAdapter(adapter, expected, func(luid uint64) (windows.GUID, error) {
		actual, err := winipcfg.LUID(luid).GUID()
		if err != nil {
			return windows.GUID{}, err
		}
		return *actual, nil
	})
}

// RequestedGUID is a request to Windows, not a substitute for checking the
// returned handle. Only this newly created handle is closed on failure.
func verifyCreatedWindowsProductAdapter(adapter windowsAdapter, expected windows.GUID, readGUID func(uint64) (windows.GUID, error)) (windowsAdapter, error) {
	luid := adapter.LUID()
	actual, err := readGUID(luid)
	if err != nil {
		adapter.Close()
		return nil, fmt.Errorf("read created Wintun identity (luid=%d): %w", luid, err)
	}
	if luid == 0 || actual != expected {
		adapter.Close()
		return nil, fmt.Errorf("created Wintun identity differs from requested product (luid=%d guid=%s expected_guid=%s)", luid, actual, expected)
	}
	return adapter, nil
}

func generateLegacyGUIDByDeviceName(name string) *windows.GUID {
	sum := md5.Sum([]byte("mihomo-optimized/wintun-exclusive/v1\x00" + name))
	return (*windows.GUID)(unsafe.Pointer(&sum[0]))
}

type windowsAdapterIdentity struct {
	InstanceID   string
	GUID         windows.GUID
	Name         string
	TunnelType   string
	FriendlyName string
	HardwareIDs  []string
	ClassGUID    windows.GUID
	Phantom      bool
	StatusKnown  bool
	DeviceStatus uint32
	ProblemCode  uint32
}

func (identity windowsAdapterIdentity) matchesProduct(name string, guid windows.GUID) bool {
	// The real PnP instance ID may be decorated by Windows. NetCfgInstanceId and
	// native product properties establish identity; its spelling and present/down
	// state do not establish whether another process holds a software-device handle.
	return identity.InstanceID != "" && identity.GUID == guid && identity.ClassGUID == windowsNetworkClass &&
		strings.EqualFold(identity.Name, name) && identity.TunnelType == legacyWindowsTunnelType &&
		identity.FriendlyName == legacyWindowsTunnelType+" Tunnel" &&
		len(identity.HardwareIDs) == 1 && strings.EqualFold(identity.HardwareIDs[0], "Wintun")
}

func (identity windowsAdapterIdentity) String() string {
	state := "unknown"
	if identity.StatusKnown {
		state = "present"
		if identity.Phantom {
			state = "phantom"
		}
	}
	return fmt.Sprintf("instance=%q guid=%s class=%s name=%q tunnel_type=%q friendly_name=%q hardware=%q pnp=%s status=0x%x problem=0x%x",
		identity.InstanceID, identity.GUID, identity.ClassGUID, identity.Name, identity.TunnelType,
		identity.FriendlyName, identity.HardwareIDs, state, identity.DeviceStatus, identity.ProblemCode)
}

type windowsInterfaceIdentity struct {
	Alias       string
	Description string
	GUID        windows.GUID
	LUID        uint64
	Index       uint32
	Type        uint32
	OperStatus  uint32
	AdminState  uint32
	Flags       uint8
}

func (identity windowsInterfaceIdentity) matchesProduct(name string, guid windows.GUID) bool {
	// Interface GUID is the product-scoped native key, not a display name.
	// NetCfg may decorate Description to make ifDescr unique, so do not use its
	// spelling (or a down/disabled link state) as an ownership requirement.
	return identity.GUID == guid && strings.EqualFold(identity.Alias, name) &&
		identity.LUID != 0 && identity.Index != 0 && identity.Type == uint32(winipcfg.IfTypePropVirtual)
}

func (identity windowsInterfaceIdentity) String() string {
	return fmt.Sprintf("alias=%q description=%q guid=%s luid=%d index=%d type=%d oper=%d admin=%d flags=0x%x",
		identity.Alias, identity.Description, identity.GUID, identity.LUID, identity.Index, identity.Type,
		identity.OperStatus, identity.AdminState, identity.Flags)
}

// windowsAdapterInspection carries what was seen when a device could not be used.
type windowsAdapterInspection struct {
	ExpectedGUID windows.GUID
	Interfaces   []windowsInterfaceIdentity
	Native       *windowsAdapterIdentity
}

func (inspection windowsAdapterInspection) failure(stage, reason string, err error) error {
	header := fmt.Sprintf("[wintun stage=%s reason=%s expected_guid=%s", stage, reason, inspection.ExpectedGUID)
	var nativeError syscall.Errno
	if errors.As(err, &nativeError) {
		code := uint32(nativeError)
		header += fmt.Sprintf(" native_code=0x%08x", code)
		if code&0xffff0000 == 0x80070000 {
			header += fmt.Sprintf(" win32_code=%d", code&0xffff)
		}
	}
	var configError windows.CONFIGRET
	if errors.As(err, &configError) {
		header += fmt.Sprintf(" cfgmgr_code=0x%08x", uint32(configError))
	}
	if inspection.Native != nil && inspection.Native.GUID != (windows.GUID{}) {
		header += fmt.Sprintf(" actual_guid=%s", inspection.Native.GUID)
	} else if len(inspection.Interfaces) == 1 {
		header += fmt.Sprintf(" actual_guid=%s", inspection.Interfaces[0].GUID)
	}
	if len(inspection.Interfaces) == 1 {
		row := inspection.Interfaces[0]
		header += fmt.Sprintf(" luid=%d index=%d if_type=%d", row.LUID, row.Index, row.Type)
	}
	if len(inspection.Interfaces) == 0 && inspection.Native == nil {
		return fmt.Errorf("%s] %w", header, err)
	}
	return fmt.Errorf("%s] %w; snapshot={interfaces=%v native={%v}}", header, err, inspection.Interfaces, inspection.Native)
}

// CheckDeviceName reports os.ErrExist when Windows already uses name for an
// interface that is neither New's own device nor one left by an older version.
// Creating the device anyway would make Wintun rename that interface. The desktop
// client asks first because it starts unattended; a standalone core keeps the
// upstream behaviour. The answer does not reserve the name: Create still decides.
func CheckDeviceName(name string) error {
	return checkWindowsDeviceName(name, readWindowsInterfaceIdentities, time.Now, time.Sleep)
}

func checkWindowsDeviceName(name string, interfaces func() ([]windowsInterfaceIdentity, error), now func() time.Time, wait func(time.Duration)) error {
	current, legacy := *generateGUIDByDeviceName(name), *generateLegacyGUIDByDeviceName(name)
	// A closed adapter can keep its row for a moment, so give it time to go.
	deadline := now().Add(500 * time.Millisecond)
	for {
		inspection := windowsAdapterInspection{ExpectedGUID: current}
		rows, err := interfaces()
		if err != nil {
			return fmt.Errorf("adapter %q: %w", name, inspection.failure("inspect", "interface_query_failed", err))
		}
		for _, row := range rows {
			// Link state does not matter: a disconnected adapter still has its name.
			if strings.EqualFold(row.Alias, name) && row.GUID != current && row.GUID != legacy {
				inspection.Interfaces = append(inspection.Interfaces, row)
			}
		}
		if len(inspection.Interfaces) == 0 {
			return nil
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return fmt.Errorf("adapter %q: %w", name, inspection.failure("inspect", "foreign_alias",
				fmt.Errorf("another network adapter already uses this name: %w", os.ErrExist)))
		}
		if remaining > 50*time.Millisecond {
			remaining = 50 * time.Millisecond
		}
		wait(remaining)
	}
}

func readWindowsInterfaceIdentities() ([]windowsInterfaceIdentity, error) {
	interfaces, err := winipcfg.GetIfTable2Ex(winipcfg.MibIfEntryNormal)
	if err != nil {
		return nil, err
	}
	rows := make([]windowsInterfaceIdentity, 0, len(interfaces))
	for _, entry := range interfaces {
		rows = append(rows, windowsInterfaceIdentity{
			Alias: entry.Alias(), Description: entry.Description(), GUID: entry.InterfaceGUID, LUID: uint64(entry.InterfaceLUID),
			Index: entry.InterfaceIndex, Type: uint32(entry.Type), OperStatus: uint32(entry.OperStatus),
			AdminState: uint32(entry.AdminStatus), Flags: uint8(entry.InterfaceAndOperStatusFlags),
		})
	}
	return rows, nil
}

// queryWindowsAdapter is read-only and never loads Wintun. OpenAdapter is not a
// query: it queues Wintun's global orphan cleanup and does not acquire ownership
// of an existing creator's software-device handle.
func queryWindowsAdapter(name string, guid windows.GUID) (windowsAdapterIdentity, error) {
	// Include non-present devices and match their actual NetCfgInstanceId. Neither
	// a hard-coded PnP instance string nor a display name is a native identity.
	devices, err := windows.SetupDiGetClassDevsEx(&windowsNetworkClass, "", 0, 0, 0, "")
	if err != nil {
		return windowsAdapterIdentity{}, err
	}
	defer devices.Close()
	var found *windowsAdapterIdentity
	var unreadableCandidate windowsAdapterIdentity
	var candidateErr error
	for index := 0; ; index++ {
		device, err := devices.EnumDeviceInfo(index)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			if found != nil {
				return *found, nil
			}
			if candidateErr != nil {
				return unreadableCandidate, candidateErr
			}
			return windowsAdapterIdentity{}, os.ErrNotExist
		}
		if err != nil {
			return windowsAdapterIdentity{}, err
		}
		actualGUID, err := readWindowsAdapterGUID(devices, device)
		if err != nil {
			// Uninstalled or unrelated network devices can have no driver key.
			// Preserve a failure for a named Wintun candidate without allowing an
			// unrelated damaged device to prevent all TUN creation on the machine.
			candidateName, nameErr := windows.SetupDiGetDeviceProperty(devices, device, &windowsWintunName)
			if nativeName, ok := candidateName.(string); nameErr == nil && ok && strings.EqualFold(nativeName, name) {
				instanceID, _ := devices.DeviceInstanceID(device)
				unreadableCandidate = windowsAdapterIdentity{InstanceID: instanceID, Name: nativeName, ClassGUID: device.ClassGUID}
				candidateErr = fmt.Errorf("read named Wintun NetCfgInstanceId: %w", err)
			}
			continue
		}
		if actualGUID != guid {
			continue
		}
		identity, err := readWindowsAdapterIdentity(devices, device, actualGUID)
		if err != nil {
			return identity, fmt.Errorf("inspect native adapter %q: %w", name, err)
		}
		if found != nil {
			return identity, fmt.Errorf("multiple native devices have NetCfgInstanceId %s (instances %q and %q)", guid, found.InstanceID, identity.InstanceID)
		}
		found = &identity
	}
}

func readWindowsAdapterGUID(devices windows.DevInfo, device *windows.DevInfoData) (windows.GUID, error) {
	driver, err := devices.OpenDevRegKey(device, windows.DICS_FLAG_GLOBAL, 0, windows.DIREG_DRV, registry.QUERY_VALUE)
	if err != nil {
		return windows.GUID{}, err
	}
	driverKey := registry.Key(driver)
	guidText, _, err := driverKey.GetStringValue("NetCfgInstanceId")
	driverKey.Close()
	if err != nil {
		return windows.GUID{}, err
	}
	return windows.GUIDFromString(guidText)
}

func readWindowsAdapterIdentity(devices windows.DevInfo, device *windows.DevInfoData, guid windows.GUID) (windowsAdapterIdentity, error) {
	identity := windowsAdapterIdentity{GUID: guid, ClassGUID: device.ClassGUID}
	var err error
	identity.InstanceID, err = devices.DeviceInstanceID(device)
	if err != nil {
		return identity, err
	}
	name, err := windows.SetupDiGetDeviceProperty(devices, device, &windowsWintunName)
	if err != nil {
		return identity, err
	}
	var ok bool
	identity.Name, ok = name.(string)
	if !ok {
		return identity, errors.New("invalid Wintun name property")
	}
	description, err := devices.DeviceRegistryProperty(device, windows.SPDRP_DEVICEDESC)
	if err != nil {
		return identity, err
	}
	descriptionText, ok := description.(string)
	if !ok || !strings.HasSuffix(descriptionText, " Tunnel") {
		return identity, errors.New("invalid Wintun device description")
	}
	identity.TunnelType = strings.TrimSuffix(descriptionText, " Tunnel")
	friendly, err := devices.DeviceRegistryProperty(device, windows.SPDRP_FRIENDLYNAME)
	if err != nil {
		return identity, err
	}
	identity.FriendlyName, ok = friendly.(string)
	if !ok {
		return identity, errors.New("invalid Wintun friendly name")
	}
	hardware, err := devices.DeviceRegistryProperty(device, windows.SPDRP_HARDWAREID)
	if err != nil {
		return identity, err
	}
	identity.HardwareIDs, ok = hardware.([]string)
	if !ok {
		return identity, errors.New("invalid Wintun hardware ID")
	}
	err = windows.CM_Get_DevNode_Status(&identity.DeviceStatus, &identity.ProblemCode, device.DevInst, 0)
	switch {
	case err == nil:
		identity.StatusKnown = true
	case errors.Is(err, windows.CR_NO_SUCH_DEVINST):
		identity.StatusKnown = true
		identity.Phantom = true
	default:
		return identity, err
	}
	return identity, nil
}
