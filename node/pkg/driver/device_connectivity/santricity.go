package device_connectivity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

var (
	santricityRef = regexp.MustCompile(`^(02000000|03000000)?([[:xdigit:]]{32})$`)
	dmKernelName  = regexp.MustCompile(`^dm-[0-9]+$`)
)

type SANtricityLookupMode int

const (
	SANtricityAttach SANtricityLookupMode = iota // explicit iSCSI stage or raw publish
	SANtricityExpand
	SANtricityUnstage
	SANtricityConfirmAbsent // unstage with no staging path or transport metadata
)

type santricityIDs struct {
	native string
	// Linux map WWID -> expected cached WWID on each slave.
	maps   map[string]string
	legacy []string
}

func santricityDeviceIDs(ref string, mode SANtricityLookupMode) (santricityIDs, error) {
	m := santricityRef.FindStringSubmatch(strings.ToLower(ref))
	if m == nil || (m[1] == "03000000" && mode == SANtricityAttach) {
		return santricityIDs{}, fmt.Errorf("unsupported SANtricity reference %q", ref)
	}
	ids := santricityIDs{native: m[2], maps: make(map[string]string)}
	if m[1] != "03000000" {
		ids.maps["3"+m[2]] = "naa." + m[2]
	}
	if m[1] != "02000000" {
		// Preserve the generic resolver's legacy ID/NGUID candidates. Never
		// strip 03000000 to derive a SCSI WWID. Only complete IDs authorize use.
		ids.legacy = []string{m[0], convertScsiIdToNguid(m[0])}
		for _, id := range ids.legacy {
			if len(id) == 32 {
				ids.maps["3"+id] = "naa." + id
			}
			if mode != SANtricityAttach {
				for _, prefix := range []string{"eui.", "uuid.", ""} {
					ids.maps[prefix+id] = prefix + id
				}
			}
		}
	}
	return ids, nil
}

func normalizedID(value string) string {
	id := strings.ToLower(strings.TrimSpace(value))
	if strings.HasPrefix(id, "uuid.") {
		id = strings.ReplaceAll(id, "-", "")
	}
	return id
}

func (ids santricityIDs) legacyMatch(id string) bool {
	for _, v := range ids.legacy {
		if strings.Contains(id, v) {
			return true
		}
	}
	return false
}

func (ids santricityIDs) matchesNative(id string) bool {
	return id == ids.native || id == "eui."+ids.native || id == "uuid."+ids.native || id == "nguid."+ids.native
}

func (r OsDeviceConnectivityHelperScsiGeneric) GetSantricityMpathDevice(ref string, mode SANtricityLookupMode) (string, error) {
	ids, err := santricityDeviceIDs(ref, mode)
	if err != nil {
		return "", err
	}
	if mode != SANtricityAttach {
		device, err := r.santricityNativeDevice(ids)
		if err != nil {
			return "", err
		}
		if device != "" {
			if err := r.requireNoSysfsID(ids, device, false); err != nil {
				return "", fmt.Errorf("cannot select native NVMe device %s: %w", device, err)
			}
			return device, nil
		}
	}
	retries, interval := WaitForMpathRetries, WaitForMpathWaitIntervalSec
	unstage := mode == SANtricityUnstage || mode == SANtricityConfirmAbsent
	if unstage {
		retries, interval = 1, 0
	}
	dev, err := r.findSantricityMap(ids, retries, interval, "")
	if _, missing := err.(*MultipathDeviceNotFoundForVolumeError); missing && !unstage {
		if err := r.Helper.ReloadMultipath(); err != nil {
			return "", err
		}
		dev, err = r.findSantricityMap(ids, retries, interval, "")
	}
	if _, missing := err.(*MultipathDeviceNotFoundForVolumeError); missing && mode != SANtricityAttach {
		if err := r.requireNoSysfsID(ids, "", mode == SANtricityConfirmAbsent); err != nil {
			return "", err
		}
	}
	return dev, err
}

func (r OsDeviceConnectivityHelperScsiGeneric) findSantricityMap(ids santricityIDs, retries, interval int, mounted string) (string, error) {
	maps := GetDmsPathHelperGeneric{executer: r.Executer}
	var device, wwid string
	_, err := maps.waitForMaps(ids.native, retries, interval, MultipathdWildcardsVolumeIdAndMpath, func(out string) (bool, error) {
		var err error
		device, wwid, err = ids.mapFromRows(out)
		return device != "", err
	})
	if err != nil {
		return "", err
	}
	if mounted != "" && device != mounted {
		return "", fmt.Errorf("mounted device %s differs from discovered device %s", mounted, device)
	}
	if _, _, err := r.verifiedMapMembers(ids, device, wwid); err != nil {
		return "", err
	}
	return device, nil
}

func sysfsGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV)
}

func (r OsDeviceConnectivityHelperScsiGeneric) santricityNativeDevice(ids santricityIDs) (string, error) {
	entries, err := r.Executer.IoutilReadDir("/sys/block")
	if err != nil {
		return "", err
	}
	var device string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "nvme") {
			continue
		}
		value, err := r.Executer.IoutilReadFile(filepath.Join("/sys/block", entry.Name(), "wwid"))
		if sysfsGone(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		id := normalizedID(string(value))
		if ids.matchesNative(id) {
			held, err := r.hasMultipathHolder(entry.Name())
			if err != nil {
				return "", err
			}
			if held {
				continue // A DM path, not a standalone native namespace.
			}
			if device != "" {
				return "", fmt.Errorf("multiple native NVMe namespaces for %s", ids.native)
			}
			device = filepath.Join(DevPath, entry.Name())
		}
	}
	return device, nil
}

func (r OsDeviceConnectivityHelperScsiGeneric) hasMultipathHolder(name string) (bool, error) {
	dir := filepath.Join("/sys/block", name, "holders")
	holders, err := r.Executer.IoutilReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, h := range holders {
		if !dmKernelName.MatchString(h.Name()) {
			continue
		}
		id, err := r.Executer.IoutilReadFile(filepath.Join(dir, h.Name(), "dm/uuid"))
		if err != nil {
			return false, err
		}
		if strings.HasPrefix(normalizedID(string(id)), "mpath-") {
			return true, nil
		}
	}
	return false, nil
}

// Glob silently ignores directory traversal errors; an unreadable inventory
// is not evidence that the volume is gone.
func (r OsDeviceConnectivityHelperScsiGeneric) requireNoSysfsID(ids santricityIDs, selectedNative string, missingStage bool) error {
	entries, err := r.Executer.IoutilReadDir("/sys/block")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var attr string
		switch {
		case dmKernelName.MatchString(entry.Name()):
			attr = "dm/uuid"
		case strings.HasPrefix(entry.Name(), "sd"):
			attr = "device/wwid"
		case strings.HasPrefix(entry.Name(), "nvme") && filepath.Join(DevPath, entry.Name()) != selectedNative:
			attr = "wwid"
		default:
			continue
		}
		dir := filepath.Join("/sys/block", entry.Name())
		file := filepath.Join(dir, attr)
		value, err := r.Executer.IoutilReadFile(file)
		if sysfsGone(err) {
			// A vanished attribute is not necessarily a vanished device.
			if _, dirErr := r.Executer.IoutilReadDir(dir); sysfsGone(dirErr) {
				continue
			} else if dirErr != nil {
				return dirErr
			}
		}
		if err != nil {
			return err
		}
		id := normalizedID(string(value))
		if id == "" && (attr != "dm/uuid" || missingStage) {
			return fmt.Errorf("empty device identity at %s", file)
		}
		if missingStage && attr == "wwid" {
			// NVMe stage can select by serial/LUN or namespace ID without a
			// matching WWID. Neither selector is in the unstage request.
			return fmt.Errorf("cannot exclude NVMe namespace %s without staging metadata", entry.Name())
		}
		if attr == "dm/uuid" {
			wwid, ok := strings.CutPrefix(id, "mpath-")
			if !ok {
				continue
			}
			id = normalizedID(wwid)
		}
		// The native suffix is a veto only for an unproven SCSI reference.
		// Never select such a device to mount, resize or delete.
		if ids.maps[id] != "" || ids.legacyMatch(id) || ids.matchesNative(id) || id == "3"+ids.native || id == "naa."+ids.native {
			return fmt.Errorf("device %s still exposes %s", file, id)
		}
	}
	return nil
}

// Never substitute another map or namespace for the actual mounted device.
func (r OsDeviceConnectivityHelperScsiGeneric) VerifySantricityMount(ref, device string) error {
	ids, err := santricityDeviceIDs(ref, SANtricityExpand)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(filepath.Base(device), "nvme") {
		_, err := r.findSantricityMap(ids, 1, 0, device)
		return err
	}
	found, err := r.santricityNativeDevice(ids)
	if err != nil {
		return err
	}
	if found != device {
		return fmt.Errorf("mounted device %s differs from discovered device %s", device, found)
	}
	return nil
}

func (ids santricityIDs) mapFromRows(output string) (device, wwid string, err error) {
	output = strings.TrimSpace(output)
	// multipathd can acknowledge an empty raw listing with a standalone "ok".
	if output == "ok" {
		return "", "", nil
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, mpathdSeparator)
		if len(fields) != 2 || strings.TrimSpace(fields[0]) == "" || !dmKernelName.MatchString(strings.TrimSpace(fields[1])) {
			return "", "", fmt.Errorf("invalid multipathd %%w,%%d row: %q", line)
		}
		id := normalizedID(fields[0])
		if ids.maps[id] == "" {
			if ids.legacyMatch(id) || id == "3"+ids.native {
				return "", "", fmt.Errorf("cannot verify legacy multipath WWID %q", id)
			}
			continue
		}
		path := filepath.Join(DevPath, strings.TrimSpace(fields[1]))
		if device != "" && (device != path || wwid != id) {
			return "", "", fmt.Errorf("multiple multipath devices for SANtricity volume: %s and %s", device, path)
		}
		device, wwid = path, id
	}
	return device, wwid, nil
}

func (r OsDeviceConnectivityHelperScsiGeneric) verifiedMapMembers(ids santricityIDs, dev, expectedMapID string) (string, []string, error) {
	base := filepath.Join("/sys/block", filepath.Base(dev))
	value, err := r.Executer.IoutilReadFile(filepath.Join(base, "dm/uuid"))
	if err != nil {
		return "", nil, err
	}
	wwid, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(string(value))), "mpath-")
	wwid = normalizedID(wwid)
	want := ids.maps[wwid]
	if !ok || want == "" || (expectedMapID != "" && wwid != expectedMapID) {
		return "", nil, fmt.Errorf("device %s has unexpected DM UUID %q", dev, strings.TrimSpace(string(value)))
	}
	// Enumerate members, not */device/wwid: a member without a cached WWID
	// must fail verification, not disappear from the set being verified.
	slaves := filepath.Join(base, "slaves")
	members, err := r.Executer.IoutilReadDir(slaves)
	if err != nil {
		return "", nil, err
	}
	if len(members) == 0 {
		return "", nil, fmt.Errorf("SANtricity map %s has no slave devices", dev)
	}
	var names []string
	for _, member := range members {
		attr := "device/wwid"
		if !strings.HasPrefix(want, "naa.") {
			if !strings.HasPrefix(member.Name(), "nvme") {
				return "", nil, fmt.Errorf("expected NVMe member, found %s", member.Name())
			}
			attr = "wwid"
		} else if !strings.HasPrefix(member.Name(), "sd") {
			return "", nil, fmt.Errorf("expected SCSI member, found %s", member.Name())
		}
		if err := r.checkSysfsID(filepath.Join(slaves, member.Name(), attr), want); err != nil {
			return "", nil, err
		}
		names = append(names, member.Name())
	}
	// %N includes ghost paths. Require a verified member marked both active
	// by DM (%t) and ready by the daemon's path checker (%T), without SG_IO.
	out, err := r.Executer.ExecuteWithTimeout(TimeOutMultipathdCmd, multipathdCmd, []string{"show", "paths", "raw", "format", "%w,%d,%t,%T"})
	if err != nil {
		return "", nil, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, mpathdSeparator)
		if len(f) == 4 && normalizedID(f[0]) == wwid && slices.Contains(names, strings.TrimSpace(f[1])) &&
			strings.TrimSpace(f[2]) == "active" && strings.TrimSpace(f[3]) == "ready" {
			return want, names, nil
		}
	}
	return "", nil, fmt.Errorf("no active and ready path for SANtricity map %s (%s)", dev, wwid)
}

func (r OsDeviceConnectivityHelperScsiGeneric) checkSysfsID(file, want string) error {
	value, err := r.Executer.IoutilReadFile(file)
	if err != nil {
		return err
	}
	if got := normalizedID(string(value)); got != want {
		return fmt.Errorf("expected %s at %s, found %q", want, file, got)
	}
	return nil
}

// Revalidate after unmount; use only the members verified immediately
// before the flush. A failed flush must not be followed by path deletion.
func (r OsDeviceConnectivityHelperScsiGeneric) UnstageSantricityMap(ref, dev string) error {
	ids, err := santricityDeviceIDs(ref, SANtricityUnstage)
	if err != nil {
		return err
	}
	want, members, err := r.verifiedMapMembers(ids, dev, "")
	if err != nil {
		return err
	}
	current, err := r.Executer.IoutilReadDir(filepath.Join("/sys/block", filepath.Base(dev), "slaves"))
	if err != nil {
		return err
	}
	if !slices.EqualFunc(current, members, func(f os.FileInfo, name string) bool { return f.Name() == name }) {
		return fmt.Errorf("membership of SANtricity map %s changed before cleanup", dev)
	}
	if err := r.FlushMultipathDevice(filepath.Base(dev)); err != nil {
		return err
	}
	if !strings.HasPrefix(want, "naa.") {
		return nil // DM over NVMe: never delete namespaces as SCSI paths.
	}
	if err := r.removePhysicalDevices(members, func(name string) error {
		return r.checkSysfsID(filepath.Join("/sys/block", name, "device/wwid"), want)
	}); err != nil {
		return err
	}
	return r.requireNoSysfsID(ids, "", false)
}
