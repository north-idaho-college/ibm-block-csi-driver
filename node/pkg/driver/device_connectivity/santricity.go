package device_connectivity

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	santricityVolumeRef = regexp.MustCompile(`^02000000([[:xdigit:]]{32})$`)
	legacySANtricityRef = regexp.MustCompile(`^(03000000)?[[:xdigit:]]{32}$`)
	dmKernelName        = regexp.MustCompile(`^dm-[0-9]+$`)
)

func (r OsDeviceConnectivityHelperScsiGeneric) GetSantricityMpathDevice(volumeRef string, transportUnknown bool) (string, error) {
	match := santricityVolumeRef.FindStringSubmatch(volumeRef)
	if len(match) == 0 {
		if legacySANtricityRef.MatchString(volumeRef) && (transportUnknown || len(volumeRef) == 32) {
			return r.GetMpathDevice(volumeRef)
		}
		return "", fmt.Errorf("unsupported SANtricity SCSI volume reference %q", volumeRef)
	}
	// Linux adds the SCSI designator type (3) to the NAA returned by sg_inq.
	wwn := match[1]
	wwid := "3" + wwn
	if transportUnknown {
		if device := r.nativeNVMeDevice(volumeRef); device != "" {
			if err := r.requireNoSysfsID("/sys/block/dm-*/dm/uuid", "mpath-"+wwid); err != nil {
				return "", fmt.Errorf("cannot select native NVMe device %s: %w", device, err)
			}
			if err := r.requireNoSysfsID("/sys/block/sd*/device/wwid", "naa."+wwn); err != nil {
				return "", fmt.Errorf("cannot select native NVMe device %s: %w", device, err)
			}
			return device, nil
		}
	}
	maps := GetDmsPathHelperGeneric{executer: r.Executer}
	find := func() (string, error) {
		var device string
		_, err := maps.waitForMaps(wwid, WaitForMpathRetries, WaitForMpathWaitIntervalSec, MultipathdWildcardsVolumeIdAndMpath,
			func(out string) (bool, error) {
				var err error
				device, err = santricityMap(out, wwid)
				return device != "", err
			})
		return device, err
	}
	dev, err := find()
	if _, missing := err.(*MultipathDeviceNotFoundForVolumeError); missing {
		if err := r.Helper.ReloadMultipath(); err != nil {
			return "", err
		}
		dev, err = find()
	}
	if _, missing := err.(*MultipathDeviceNotFoundForVolumeError); missing && transportUnknown {
		// Flushing a map can succeed before removing its SCSI paths fails.
		// Do not acknowledge detach on retry while the host still sees the LU.
		if err := r.requireNoSysfsID("/sys/block/sd*/device/wwid", "naa."+wwn); err != nil {
			return "", err
		}
	}
	if err != nil {
		return "", err
	}
	if err := r.verifySantricityWWN(dev, wwn); err != nil {
		return "", err
	}
	return dev, nil
}

func (r OsDeviceConnectivityHelperScsiGeneric) requireNoSysfsID(pattern, id string) error {
	files, err := r.Executer.FilepathGlob(pattern)
	if err != nil {
		return err
	}
	for _, file := range files {
		value, err := r.Executer.IoutilReadFile(file)
		if err != nil {
			return err
		}
		if strings.EqualFold(strings.TrimSpace(string(value)), id) {
			return fmt.Errorf("device %s still exposes %s", file, id)
		}
	}
	return nil
}

// For an existing filesystem mount or raw block bind, the kernel already
// identifies the device. Never substitute a different map or NVMe namespace.
func (r OsDeviceConnectivityHelperScsiGeneric) VerifySantricityMount(volumeRef, device string) error {
	match := santricityVolumeRef.FindStringSubmatch(volumeRef)
	if len(match) == 0 && !legacySANtricityRef.MatchString(volumeRef) {
		return fmt.Errorf("unsupported SANtricity volume reference %q", volumeRef)
	}
	if len(match) == 0 || !dmKernelName.MatchString(filepath.Base(device)) {
		discovered, err := r.GetMpathDevice(volumeRef)
		if err != nil {
			return err
		}
		if discovered != device {
			return fmt.Errorf("mounted device %s differs from discovered device %s", device, discovered)
		}
		return nil
	}
	id, err := r.Executer.IoutilReadFile(filepath.Join("/sys/block", filepath.Base(device), "dm/uuid"))
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(string(id)), "mpath-3"+match[1]) {
		return fmt.Errorf("mounted device %s has unexpected DM UUID %q", device, strings.TrimSpace(string(id)))
	}
	return r.verifySantricityWWN(device, match[1])
}

func (r OsDeviceConnectivityHelperScsiGeneric) verifySantricityWWN(dev, wwn string) error {
	inquiryWWN, err := r.Helper.GetWwnByScsiInq(dev)
	if err != nil {
		// The map exists. Do not let an unreadable VPD page look like a
		// missing map (which would make NodeUnstageVolume skip cleanup).
		return fmt.Errorf("cannot verify SANtricity map %s: %w", dev, err)
	}
	if !strings.EqualFold(inquiryWWN, wwn) {
		return &ErrorWrongDeviceFound{dev, wwn, inquiryWWN}
	}
	return nil
}

func santricityMap(output, wwid string) (string, error) {
	var device string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		id, name, ok := strings.Cut(line, mpathdSeparator)
		name = strings.TrimSpace(name)
		if !ok || strings.TrimSpace(id) == "" || !dmKernelName.MatchString(name) {
			return "", fmt.Errorf("invalid multipathd %%w,%%d row: %q", line)
		}
		if !strings.EqualFold(strings.TrimSpace(id), wwid) {
			continue
		}
		path := filepath.Join(DevPath, name)
		if device != "" && device != path {
			return "", fmt.Errorf("multiple multipath devices for WWID %s: %s and %s", wwid, device, path)
		}
		device = path
	}
	return device, nil
}
