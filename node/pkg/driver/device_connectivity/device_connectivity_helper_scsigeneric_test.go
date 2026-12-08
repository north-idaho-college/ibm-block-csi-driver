/**
 * Copyright 2019 IBM Corp.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package device_connectivity_test

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/ibm/ibm-block-csi-driver/node/logger"
	"github.com/ibm/ibm-block-csi-driver/node/mocks"
	"github.com/ibm/ibm-block-csi-driver/node/pkg/driver/device_connectivity"
	"github.com/ibm/ibm-block-csi-driver/node/pkg/driver/executer"
)

var (
	volumeUuid  = "6oui000vendorsi0vendorsie0000000"
	volumeNguid = "vendorsie0000000oui0000vendorsi0"
)

func NewOsDeviceConnectivityHelperScsiGenericForTest(
	executer executer.ExecuterInterface,
	helper device_connectivity.OsDeviceConnectivityHelperInterface,
	mutexLock *sync.Mutex,
) device_connectivity.OsDeviceConnectivityHelperScsiGenericInterface {
	return &device_connectivity.OsDeviceConnectivityHelperScsiGeneric{
		Executer:        executer,
		Helper:          helper,
		MutexMultipathF: mutexLock,
	}
}

func NewOsDeviceConnectivityHelperGenericForTest(
	executer executer.ExecuterInterface,
	helper device_connectivity.GetDmsPathHelperInterface,

) device_connectivity.OsDeviceConnectivityHelperInterface {
	return &device_connectivity.OsDeviceConnectivityHelperGeneric{
		Executer: executer,
		Helper:   helper,
	}
}

type GetDmsPathReturn struct {
	dmPath string
	err    error
}

type GetWwnByScsiInqReturn struct {
	wwn string
	err error
}

type ReloadMultipathReturn struct {
	err error
}

type GetVolumeIdVariationsReturn struct {
	err error
}

const santricityWWN = "600abcdef0123456789abcdef0123456"

func expectMapQuery(exec *mocks.MockExecuterInterface, rows string) *gomock.Call {
	return exec.EXPECT().ExecuteWithTimeout(device_connectivity.TimeOutMultipathdCmd, "multipathd",
		[]string{"show", "maps", "raw", "format", "%w,%d"}).Return([]byte(rows), nil)
}

func expectPathQuery(exec *mocks.MockExecuterInterface, rows string) *gomock.Call {
	return exec.EXPECT().ExecuteWithTimeout(device_connectivity.TimeOutMultipathdCmd, "multipathd",
		[]string{"show", "paths", "raw", "format", "%w,%d,%t,%T"}).Return([]byte(rows), nil)
}

func testSlaves(t *testing.T, names ...string) []os.FileInfo {
	t.Helper()
	var slaves []os.FileInfo
	for _, name := range names {
		info, err := (fstest.MapFS{name: {}}).Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		slaves = append(slaves, info)
	}
	return slaves
}

func TestSANtricityMapLookup(t *testing.T) {
	const wwn = santricityWWN
	const ref = "02000000" + wwn
	const wwid = "3" + wwn
	const dm = "/dev/dm-3"
	for _, tc := range []struct {
		name        string
		rows        string
		nextPoll    string
		afterReload string
		wantDevice  string
		wantMissing bool
		commandErr  error
	}{
		{name: "uppercase map", rows: strings.ToUpper(wwid) + ",dm-3", wantDevice: dm},
		{name: "ACK then verified map", rows: "  ok\n", nextPoll: wwid + ",dm-3", wantDevice: dm},
		{name: "persistent ACK", rows: "ok\n", wantMissing: true},
		{name: "appears after reload", rows: wwid + "0,dm-5", afterReload: wwid + ",dm-3", wantDevice: dm},
		{name: "partial or longer WWID", rows: wwid[1:] + ",dm-3\n" + wwid + "0,dm-4", wantMissing: true},
		{name: "ambiguous", rows: wwid + ",dm-3\n" + wwid + ",dm-4"},
		{name: "malformed output", rows: "multipathd unavailable"},
		{name: "ACK mixed with row", rows: "ok\n" + wwid + ",dm-3"},
		{name: "row mixed with ACK", rows: wwid + ",dm-3\nok"},
		{name: "uppercase ACK", rows: "OK"},
		{name: "longer token", rows: "okay"},
		{name: "daemon failure", rows: "fail"},
		{name: "daemon timeout", rows: "timeout"},
		{name: "unsuccessful command with ACK", rows: "ok", commandErr: errors.New("command failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				exec := mocks.NewMockExecuterInterface(ctrl)
				helper := mocks.NewMockOsDeviceConnectivityHelperInterface(ctrl)
				r := NewOsDeviceConnectivityHelperScsiGenericForTest(exec, helper, nil)
				first := expectMapQuery(exec, tc.rows).Return([]byte(tc.rows), tc.commandErr)
				if tc.nextPoll != "" {
					expectMapQuery(exec, tc.nextPoll).After(first)
				}
				if tc.afterReload != "" || tc.wantMissing {
					retries := device_connectivity.WaitForMpathRetries
					reload := helper.EXPECT().ReloadMultipath().Return(nil).After(first.Times(retries))
					if tc.wantMissing {
						expectMapQuery(exec, tc.rows).Times(retries).After(reload)
					} else {
						expectMapQuery(exec, tc.afterReload).After(reload)
					}
				}
				if tc.wantDevice != "" {
					exec.EXPECT().IoutilReadFile("/sys/block/dm-3/dm/uuid").Return([]byte("mpath-"+wwid), nil)
					exec.EXPECT().IoutilReadDir("/sys/block/dm-3/slaves").Return(testSlaves(t, "sdb", "sdc"), nil)
					for _, slave := range []string{"sdb", "sdc"} {
						exec.EXPECT().IoutilReadFile("/sys/block/dm-3/slaves/"+slave+"/device/wwid").Return([]byte("naa."+strings.ToUpper(wwn)+"\n"), nil)
					}
					expectPathQuery(exec, wwid+",sdb,failed,faulty\n"+wwid+",sdc,active,ready")
				}
				got, err := r.GetSantricityMpathDevice(ref, device_connectivity.SANtricityAttach)
				_, missing := err.(*device_connectivity.MultipathDeviceNotFoundForVolumeError)
				if got != tc.wantDevice || (err == nil) != (tc.wantDevice != "") || missing != tc.wantMissing {
					t.Fatalf("got %q, %v (missing=%v)", got, err, missing)
				}
			})
		})
	}
}

func TestSANtricityMountIdentity(t *testing.T) {
	const wwid = "3" + santricityWWN
	for _, tc := range []struct {
		name        string
		rows        string
		uuid        string
		checkSlaves bool
		lastWWID    string
		readErr     error
		pathRows    string
	}{
		{name: "wrong map", rows: wwid + ",dm-4"},
		{name: "ACK cannot verify a mounted map", rows: "ok\n"},
		{name: "path ACK cannot verify readiness", rows: wwid + ",dm-3", uuid: "mpath-" + wwid, checkSlaves: true, lastWWID: "naa." + santricityWWN, pathRows: "ok\n"},
		{name: "failed paths only", rows: wwid + ",dm-3", uuid: "mpath-" + wwid, checkSlaves: true, lastWWID: "naa." + santricityWWN,
			pathRows: wwid + ",sdb,failed,ready\n" + wwid + ",sdc,active,faulty\n" + wwid + ",sdz,active,ready"},
		{name: "ghost paths only", rows: wwid + ",dm-3", uuid: "mpath-" + wwid, checkSlaves: true, lastWWID: "naa." + santricityWWN, pathRows: wwid + ",sdb,active,ghost"},
		{name: "wrong UUID", rows: wwid + ",dm-3", uuid: "mpath-" + wwid + "0"},
		{name: "no slaves", rows: wwid + ",dm-3", uuid: "mpath-" + wwid, checkSlaves: true},
		{name: "mixed WWIDs", rows: wwid + ",dm-3", uuid: "mpath-" + wwid, checkSlaves: true, lastWWID: "naa." + santricityWWN[:31] + "7"},
		{name: "slave WWID missing", rows: wwid + ",dm-3", uuid: "mpath-" + wwid, checkSlaves: true, readErr: os.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := mocks.NewMockExecuterInterface(gomock.NewController(t))
			r := device_connectivity.NewOsDeviceConnectivityHelperScsiGeneric(exec, false)
			expectMapQuery(exec, tc.rows)
			if tc.uuid != "" {
				exec.EXPECT().IoutilReadFile("/sys/block/dm-3/dm/uuid").Return([]byte(tc.uuid), nil)
			}
			if tc.checkSlaves {
				var slaves []os.FileInfo
				if tc.lastWWID != "" || tc.readErr != nil {
					slaves = testSlaves(t, "sdb", "sdc")
					exec.EXPECT().IoutilReadFile("/sys/block/dm-3/slaves/sdb/device/wwid").Return([]byte("naa."+santricityWWN), nil)
					exec.EXPECT().IoutilReadFile("/sys/block/dm-3/slaves/sdc/device/wwid").Return([]byte(tc.lastWWID), tc.readErr)
				}
				exec.EXPECT().IoutilReadDir("/sys/block/dm-3/slaves").Return(slaves, nil)
			}
			if tc.pathRows != "" {
				expectPathQuery(exec, tc.pathRows)
			}
			if err := r.VerifySantricityMount("02000000"+santricityWWN, "/dev/dm-3"); err == nil {
				t.Fatal("verified an unavailable or mismatched mounted map")
			}
		})
	}
}

func TestSANtricityLegacyLookup(t *testing.T) {
	const nguid = "eui.789abcdef012345600abcd0ef0123456"
	exec := mocks.NewMockExecuterInterface(gomock.NewController(t))
	r := device_connectivity.NewOsDeviceConnectivityHelperScsiGeneric(exec, false)
	exec.EXPECT().IoutilReadDir("/sys/block").Return(nil, nil)
	expectMapQuery(exec, nguid+",dm-3")
	exec.EXPECT().IoutilReadFile("/sys/block/dm-3/dm/uuid").Return([]byte("mpath-"+nguid), nil)
	exec.EXPECT().IoutilReadDir("/sys/block/dm-3/slaves").Return(testSlaves(t, "nvme1n1"), nil)
	exec.EXPECT().IoutilReadFile("/sys/block/dm-3/slaves/nvme1n1/wwid").Return([]byte(nguid), nil)
	expectPathQuery(exec, nguid+",nvme1n1,active,ready")
	if dev, err := r.GetSantricityMpathDevice(santricityWWN, device_connectivity.SANtricityExpand); err != nil || dev != "/dev/dm-3" {
		t.Fatalf("legacy NGUID map: got %q, %v", dev, err)
	}
	t.Run("NVMe members are not standalone namespaces", func(t *testing.T) {
		exec := mocks.NewMockExecuterInterface(gomock.NewController(t))
		r := device_connectivity.NewOsDeviceConnectivityHelperScsiGeneric(exec, false)
		const id = "eui." + santricityWWN
		members := testSlaves(t, "nvme1n1", "nvme2n1")
		exec.EXPECT().IoutilReadDir("/sys/block").Return(members, nil)
		expectMapQuery(exec, id+",dm-3")
		exec.EXPECT().IoutilReadFile("/sys/block/dm-3/dm/uuid").Return([]byte("mpath-"+id), nil)
		exec.EXPECT().IoutilReadDir("/sys/block/dm-3/slaves").Return(members, nil)
		for _, path := range []string{"nvme1n1", "nvme2n1"} {
			base := "/sys/block/" + path
			exec.EXPECT().IoutilReadFile(base+"/wwid").Return([]byte(id), nil)
			exec.EXPECT().IoutilReadDir(base+"/holders").Return(testSlaves(t, "dm-3"), nil)
			exec.EXPECT().IoutilReadFile(base+"/holders/dm-3/dm/uuid").Return([]byte("mpath-"+id), nil)
			exec.EXPECT().IoutilReadFile("/sys/block/dm-3/slaves/"+path+"/wwid").Return([]byte(id), nil)
		}
		expectPathQuery(exec, id+",nvme2n1,active,ready")
		if dev, err := r.GetSantricityMpathDevice(santricityWWN, device_connectivity.SANtricityUnstage); err != nil || dev != "/dev/dm-3" {
			t.Fatalf("DM over NVMe: got %q, %v", dev, err)
		}
	})

	ref := "03000000" + santricityWWN
	exec.EXPECT().IoutilReadDir("/sys/block").Return(nil, nil)
	expectMapQuery(exec, "unrecognized-"+ref+",dm-3")
	var missing *device_connectivity.MultipathDeviceNotFoundForVolumeError
	if _, err := r.GetSantricityMpathDevice(ref, device_connectivity.SANtricityUnstage); err == nil || errors.As(err, &missing) {
		t.Fatalf("unverifiable legacy map must not authorize use or absence: %v", err)
	}
	exec.EXPECT().IoutilReadDir("/sys/block").Return(nil, nil)
	expectMapQuery(exec, "")
	exec.EXPECT().IoutilReadDir("/sys/block").Return(testSlaves(t, "sdb"), nil)
	exec.EXPECT().IoutilReadFile("/sys/block/sdb/device/wwid").Return([]byte("naa."+santricityWWN), nil)
	if _, err := r.GetSantricityMpathDevice(ref, device_connectivity.SANtricityUnstage); err == nil || errors.As(err, &missing) {
		t.Fatalf("orphan after native miss: %v", err)
	}
}

func TestSANtricityCleanupMembership(t *testing.T) {
	const wwid = "3" + santricityWWN
	const want = "naa." + santricityWWN
	for _, scenario := range []string{"verified", "new slave", "reused name", "late orphan"} {
		t.Run(scenario, func(t *testing.T) {
			exec := mocks.NewMockExecuterInterface(gomock.NewController(t))
			r := device_connectivity.NewOsDeviceConnectivityHelperScsiGeneric(exec, false)
			members := testSlaves(t, "sdb")
			exec.EXPECT().IoutilReadFile("/sys/block/dm-3/dm/uuid").Return([]byte("mpath-"+wwid), nil)
			exec.EXPECT().IoutilReadDir("/sys/block/dm-3/slaves").Return(members, nil)
			exec.EXPECT().IoutilReadFile("/sys/block/dm-3/slaves/sdb/device/wwid").Return([]byte(want), nil)
			expectPathQuery(exec, wwid+",sdb,active,ready")
			if scenario == "new slave" {
				exec.EXPECT().IoutilReadDir("/sys/block/dm-3/slaves").Return(testSlaves(t, "sdb", "sdc"), nil)
			} else {
				exec.EXPECT().IoutilReadDir("/sys/block/dm-3/slaves").Return(members, nil)
				f, err := os.CreateTemp(t.TempDir(), "delete")
				if err != nil {
					t.Fatal(err)
				}
				last := want
				if scenario == "reused name" {
					last = "naa." + santricityWWN[:31] + "7"
				}
				gomock.InOrder(
					exec.EXPECT().ExecuteWithTimeoutSilently(device_connectivity.TimeOutBlockDevCmd, "blockdev", []string{"--flushbufs", "/dev/dm-3"}),
					exec.EXPECT().ExecuteWithTimeout(device_connectivity.TimeOutMultipathCmd, "multipath", []string{"-f", "/dev/dm-3"}),
					exec.EXPECT().IoutilReadFile("/sys/block/sdb/device/wwid").Return([]byte(want), nil),
					exec.EXPECT().ExecuteWithTimeoutSilently(device_connectivity.TimeOutBlockDevCmd, "blockdev", []string{"--flushbufs", "/dev/sdb"}),
					exec.EXPECT().OsOpenFile("/sys/block/sdb/device/delete", gomock.Any(), gomock.Any()).Return(f, nil),
					exec.EXPECT().IoutilReadFile("/sys/block/sdb/device/wwid").Return([]byte(last), nil),
				)
				if scenario != "reused name" {
					exec.EXPECT().FileWriteString(f, "1").Return(1, nil)
					if scenario == "late orphan" {
						exec.EXPECT().IoutilReadDir("/sys/block").Return(testSlaves(t, "sdc"), nil)
						exec.EXPECT().IoutilReadFile("/sys/block/sdc/device/wwid").Return([]byte(want), nil)
					} else {
						exec.EXPECT().IoutilReadDir("/sys/block").Return(nil, nil)
					}
				}
			}
			err := r.UnstageSantricityMap("02000000"+santricityWWN, "/dev/dm-3")
			if (err == nil) != (scenario == "verified") {
				t.Fatalf("cleanup: %v", err)
			}
		})
	}
}

func TestSANtricitySinglePassUnstage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		firstErr     error
		stillPresent bool
		orphan       bool
		survivingMap bool
		missingStage bool
		wantAbsent   bool
		listErr      error
	}{
		{name: "fully detached", wantAbsent: true},
		{name: "fully detached without staging directory", wantAbsent: true, missingStage: true},
		{name: "vanished path", firstErr: os.ErrNotExist, wantAbsent: true},
		{name: "detached kernfs entry", firstErr: syscall.ENODEV, wantAbsent: true},
		{name: "orphan after vanished path", firstErr: syscall.ENODEV, orphan: true},
		{name: "map absent from daemon but still in sysfs", survivingMap: true},
		{name: "attribute vanished but path still present", firstErr: os.ErrNotExist, stillPresent: true, missingStage: true},
		{name: "empty WWID on surviving path", stillPresent: true},
		{name: "unreadable identity", firstErr: os.ErrPermission},
		{name: "unreadable inventory", listErr: os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				exec := mocks.NewMockExecuterInterface(gomock.NewController(t))
				r := device_connectivity.NewOsDeviceConnectivityHelperScsiGeneric(exec, false)
				exec.EXPECT().IoutilReadDir("/sys/block").Return(nil, nil)
				expectMapQuery(exec, "ok\n") // No second query or reload is permitted.
				var names []string
				if tc.firstErr != nil || tc.stillPresent {
					names = append(names, "sdb")
					const file = "/sys/block/sdb/device/wwid"
					var err error
					if tc.firstErr != nil {
						err = &os.PathError{Op: "read", Path: file, Err: tc.firstErr}
					}
					exec.EXPECT().IoutilReadFile(file).Return(nil, err)
					if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
						var dirErr error
						if !tc.stillPresent {
							dirErr = os.ErrNotExist
						}
						exec.EXPECT().IoutilReadDir("/sys/block/sdb").Return(nil, dirErr)
					}
				}
				if tc.orphan {
					names = append(names, "sdc")
					exec.EXPECT().IoutilReadFile("/sys/block/sdc/device/wwid").Return([]byte("naa."+santricityWWN), nil)
				}
				if tc.survivingMap {
					names = append(names, "dm-3")
					exec.EXPECT().IoutilReadFile("/sys/block/dm-3/dm/uuid").Return([]byte("mpath-3"+santricityWWN), nil)
				}
				exec.EXPECT().IoutilReadDir("/sys/block").Return(testSlaves(t, names...), tc.listErr)
				start := time.Now()
				mode := device_connectivity.SANtricityUnstage
				if tc.missingStage {
					mode = device_connectivity.SANtricityConfirmAbsent
				}
				dev, err := r.GetSantricityMpathDevice("02000000"+santricityWWN, mode)
				var missing *device_connectivity.MultipathDeviceNotFoundForVolumeError
				if dev != "" || err == nil || errors.As(err, &missing) != tc.wantAbsent || time.Since(start) != 0 {
					t.Fatalf("got device %q, err %v, elapsed %v", dev, err, time.Since(start))
				}
			})
		})
	}
}

func TestSANtricityMissingStageWithSerialSelectedNamespace(t *testing.T) {
	const byID = "/dev/disk/by-id/nvme-NetApp_E-Series_EXAMPLE_4"
	const ref = "02000000" + santricityWWN
	exec := mocks.NewMockExecuterInterface(gomock.NewController(t))
	exec.EXPECT().FilepathGlob(byID).Return([]string{byID}, nil)
	nvme := device_connectivity.NewOsDeviceConnectivityNvmeOFc(exec, false, "nvmeofc")
	if path, err := nvme.GetMpathDevice(ref, 4, "EXAMPLE"); err != nil || path != byID {
		t.Fatalf("serial/LUN lookup: %q, %v", path, err)
	}
	exec.EXPECT().IoutilReadDir("/sys/block").Return(testSlaves(t, "nvme0n1"), nil).Times(2)
	exec.EXPECT().IoutilReadFile("/sys/block/nvme0n1/wwid").Return([]byte("eui.0000000000000001"), nil).Times(2)
	expectMapQuery(exec, "ok\n")
	r := device_connectivity.NewOsDeviceConnectivityHelperScsiGeneric(exec, false)
	dev, err := r.GetSantricityMpathDevice(ref, device_connectivity.SANtricityConfirmAbsent)
	var missing *device_connectivity.MultipathDeviceNotFoundForVolumeError
	if dev != "" || err == nil || errors.As(err, &missing) {
		t.Fatalf("cannot rule out the serial-selected namespace: %q, %v", dev, err)
	}
}

func TestSANtricityReferenceGuard(t *testing.T) {
	const wwn = "600abcdef0123456789abcdef0123456"
	ctrl := gomock.NewController(t)
	exec := mocks.NewMockExecuterInterface(ctrl)
	r := device_connectivity.NewOsDeviceConnectivityHelperScsiGeneric(exec, false)
	for _, ref := range []string{"", "02000000", "02000000" + wwn[:31], "02000000" + wwn + "0", "02000000" + wwn[:31] + "z", "03000000" + wwn} {
		if dev, err := r.GetSantricityMpathDevice(ref, device_connectivity.SANtricityAttach); dev != "" || err == nil {
			t.Errorf("unexpected result for %q: %q, %v", ref, dev, err)
		}
	}
	for _, prefix := range []string{"02000000", "03000000"} {
		exec.EXPECT().IoutilReadDir("/sys/block").Return(testSlaves(t, "nvme0n1"), nil).Times(2)
		exec.EXPECT().IoutilReadFile("/sys/block/nvme0n1/wwid").Return([]byte("eui."+wwn+"\n"), nil)
		exec.EXPECT().IoutilReadDir("/sys/block/nvme0n1/holders").Return(nil, nil)
		if dev, err := r.GetSantricityMpathDevice(prefix+strings.ToUpper(wwn), device_connectivity.SANtricityExpand); dev != "/dev/nvme0n1" || err != nil {
			t.Errorf("native NVMe: got %q, %v", dev, err)
		}
	}
	exec.EXPECT().IoutilReadDir("/sys/block").Return(testSlaves(t, "nvme0n1", "dm-3"), nil).Times(2)
	exec.EXPECT().IoutilReadFile("/sys/block/nvme0n1/wwid").Return([]byte("eui."+wwn), nil)
	exec.EXPECT().IoutilReadDir("/sys/block/nvme0n1/holders").Return(nil, nil)
	file := "/sys/block/dm-3/dm/uuid"
	exec.EXPECT().IoutilReadFile(file).Return([]byte("mpath-3"+wwn), nil)
	if dev, err := r.GetSantricityMpathDevice("02000000"+wwn, device_connectivity.SANtricityUnstage); dev != "" || err == nil {
		t.Errorf("ambiguous transport: got %q, %v", dev, err)
	}
	// A repeated unstage of a detached native volume keeps the old
	// typed not-found result, rather than trying to derive a SCSI WWID.
	ref := "03000000" + wwn
	exec.EXPECT().IoutilReadDir("/sys/block").Return(nil, nil).Times(2)
	expectMapQuery(exec, "")
	if _, err := r.GetSantricityMpathDevice(ref, device_connectivity.SANtricityUnstage); reflect.TypeOf(err) != reflect.TypeOf(&device_connectivity.MultipathDeviceNotFoundForVolumeError{}) {
		t.Fatalf("detached legacy volume: got %v", err)
	}
}

func TestGetMpathDevice(t *testing.T) {
	testCases := []struct {
		name                        string
		expErrType                  reflect.Type
		expErr                      error
		expDMPath                   string
		getDmsPathReturn            []GetDmsPathReturn
		getWwnByScsiInqReturn       []GetWwnByScsiInqReturn
		reloadMultipathReturn       []ReloadMultipathReturn
		getVolumeIdVariationsReturn []GetVolumeIdVariationsReturn
	}{
		{
			name: "Should fail when WaitForDmToExist did not find any dm device",
			getDmsPathReturn: []GetDmsPathReturn{
				GetDmsPathReturn{
					dmPath: "",
					err:    nil,
				},
				GetDmsPathReturn{
					dmPath: "",
					err:    nil,
				},
			},

			reloadMultipathReturn: []ReloadMultipathReturn{
				ReloadMultipathReturn{
					err: nil,
				},
			},

			expErrType: reflect.TypeOf(&device_connectivity.MultipathDeviceNotFoundForVolumeError{}),
			expDMPath:  "",
		},

		{
			name: "Should fail when WaitForDmToExist found more than 1 dm for volume",
			getDmsPathReturn: []GetDmsPathReturn{
				GetDmsPathReturn{
					dmPath: "",
					err:    nil,
				},
				GetDmsPathReturn{
					dmPath: "",
					err:    &device_connectivity.MultipleDmFieldValuesError{"", nil},
				},
			},

			reloadMultipathReturn: []ReloadMultipathReturn{
				ReloadMultipathReturn{
					err: nil,
				},
			},

			expErrType: reflect.TypeOf(&device_connectivity.MultipleDmFieldValuesError{}),
			expDMPath:  "",
		},

		{
			name: "Should fail on dm validation via GetWwnByScsiInq",
			getDmsPathReturn: []GetDmsPathReturn{
				GetDmsPathReturn{
					dmPath: "",
					err:    nil,
				},
				GetDmsPathReturn{
					dmPath: "/dev/dm-1",
					err:    nil,
				},
			},

			reloadMultipathReturn: []ReloadMultipathReturn{
				ReloadMultipathReturn{
					err: nil,
				},
			},

			getWwnByScsiInqReturn: []GetWwnByScsiInqReturn{
				GetWwnByScsiInqReturn{
					wwn: "otheruuid",
					err: nil,
				},
			},

			expErrType: reflect.TypeOf(&device_connectivity.ErrorWrongDeviceFound{}),
			expDMPath:  "",
		},

		{
			name: "Should succeed to GetMpathDevice on first call to GetDmsPath",
			getDmsPathReturn: []GetDmsPathReturn{
				GetDmsPathReturn{
					dmPath: "/dev/dm-1",
					err:    nil,
				},
			},
			getWwnByScsiInqReturn: []GetWwnByScsiInqReturn{
				GetWwnByScsiInqReturn{
					wwn: volumeUuid,
					err: nil,
				},
			},

			expErr:    nil,
			expDMPath: "/dev/dm-1",
		},

		{
			name: "Should succeed to GetMpathDevice on second call to GetDmsPath",
			getDmsPathReturn: []GetDmsPathReturn{
				GetDmsPathReturn{
					dmPath: "",
					err:    nil,
				},
				GetDmsPathReturn{
					dmPath: "/dev/dm-1",
					err:    nil,
				},
			},

			reloadMultipathReturn: []ReloadMultipathReturn{
				ReloadMultipathReturn{
					err: nil,
				},
			},

			getWwnByScsiInqReturn: []GetWwnByScsiInqReturn{
				GetWwnByScsiInqReturn{
					wwn: volumeUuid,
					err: nil,
				},
			},

			expErr:    nil,
			expDMPath: "/dev/dm-1",
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			fakeExecuter := mocks.NewMockExecuterInterface(mockCtrl)
			fakeExecuter.EXPECT().FilepathGlob("/sys/block/nvme*n*").Return(nil, nil)
			fakeExecuter.EXPECT().ExecuteWithTimeout(
				device_connectivity.TimeOutMultipathCmd,
				"nvme",
				[]string{"list"},
			).Return([]byte(""), nil).AnyTimes()
			fake_helper := mocks.NewMockOsDeviceConnectivityHelperInterface(mockCtrl)
			fake_mutex := &sync.Mutex{}
			volumeIdVariations := []string{volumeUuid, volumeNguid}

			fake_helper.EXPECT().GetVolumeIdVariations(volumeUuid).Return(volumeIdVariations)

			for _, r := range tc.getDmsPathReturn {
				fake_helper.EXPECT().GetDmsPath(volumeIdVariations).Return(
					r.dmPath,
					r.err)
			}

			for _, r := range tc.reloadMultipathReturn {
				fake_helper.EXPECT().ReloadMultipath().Return(
					r.err)
			}

			for _, r := range tc.getWwnByScsiInqReturn {
				fake_helper.EXPECT().GetWwnByScsiInq("/dev/dm-1").Return(
					r.wwn,
					r.err)
			}

			o := NewOsDeviceConnectivityHelperScsiGenericForTest(fakeExecuter, fake_helper, fake_mutex)
			DMPath, err := o.GetMpathDevice(volumeUuid)
			if tc.expErr != nil || tc.expErrType != nil {
				if err == nil {
					t.Fatalf("Expected to fail with error, got success.")
				}
				if tc.expErrType != nil {
					if reflect.TypeOf(err) != tc.expErrType {
						t.Fatalf("Expected error type %v, got different error %v", tc.expErrType, reflect.TypeOf(err))
					}
				} else {
					if err.Error() != tc.expErr.Error() {
						t.Fatalf("Expected error %s, got %s", tc.expErr, err.Error())
					}
				}
			}

			if tc.expDMPath != DMPath {
				logger.Error(err)
				t.Fatalf("Expected found device mapper  %v, got %v", tc.expDMPath, DMPath)
			}

		})
	}

}

type WaitForDmToExistReturn struct {
	out string
	err error
}

type ExtractDmFieldValuesReturn struct {
	mpathdOutput  string
	dmFieldValues map[string]bool
}

type GetFullDmPathReturn struct {
	dmFieldValues map[string]bool
	dmPath        string
	err           error
}

func TestGetDmsPath(t *testing.T) {
	testCases := []struct {
		name                       string
		expErrType                 reflect.Type
		expErr                     error
		expDMPath                  string
		waitForDmToExistReturn     []WaitForDmToExistReturn
		extractDmFieldValuesReturn []ExtractDmFieldValuesReturn
		getFullDmPathReturn        []GetFullDmPathReturn
	}{
		{
			name: "Should fail when WaitForDmToExist did not find any dm device",
			waitForDmToExistReturn: []WaitForDmToExistReturn{
				WaitForDmToExistReturn{
					out: "",
					err: &device_connectivity.MultipathDeviceNotFoundForVolumeError{""},
				},
			},

			expErrType: reflect.TypeOf(&device_connectivity.MultipathDeviceNotFoundForVolumeError{}),
			expDMPath:  "",
		},

		{
			name: "Should fail when WaitForDmToExist found more than 1 dm for volume",
			waitForDmToExistReturn: []WaitForDmToExistReturn{
				WaitForDmToExistReturn{
					out: fmt.Sprintf("dm-1,%s\ndm-2,%s\ndm-3,%s", volumeUuid, "otheruuid", volumeUuid),
					err: nil,
				},
			},

			extractDmFieldValuesReturn: []ExtractDmFieldValuesReturn{
				ExtractDmFieldValuesReturn{
					mpathdOutput: fmt.Sprintf("dm-1,%s\ndm-2,%s\ndm-3,%s", volumeUuid, "otheruuid", volumeUuid),
					dmFieldValues: map[string]bool{
						"dm-1": true,
						"dm-2": true,
						"dm-3": true,
					},
				},
			},

			getFullDmPathReturn: []GetFullDmPathReturn{
				GetFullDmPathReturn{
					dmFieldValues: map[string]bool{
						"dm-1": true,
						"dm-2": true,
						"dm-3": true,
					},
					dmPath: "",
					err:    &device_connectivity.MultipleDmFieldValuesError{"", map[string]bool{}},
				},
			},

			expErrType: reflect.TypeOf(&device_connectivity.MultipleDmFieldValuesError{}),
			expDMPath:  "",
		},

		{
			name: "Should succeed to GetDmPath with space in start of input",
			waitForDmToExistReturn: []WaitForDmToExistReturn{
				WaitForDmToExistReturn{
					out: fmt.Sprintf(" dm-1,%s", volumeUuid),
					err: nil,
				},
			},

			extractDmFieldValuesReturn: []ExtractDmFieldValuesReturn{
				ExtractDmFieldValuesReturn{
					mpathdOutput: fmt.Sprintf(" dm-1,%s", volumeUuid),
					dmFieldValues: map[string]bool{
						"dm-1": true,
					},
				},
			},

			getFullDmPathReturn: []GetFullDmPathReturn{
				GetFullDmPathReturn{
					dmFieldValues: map[string]bool{
						"dm-1": true,
					},
					dmPath: "/dev/dm-1",
					err:    nil,
				},
			},

			expErr:    nil,
			expDMPath: "/dev/dm-1",
		},

		{
			name: "Should succeed to GetDmPath",
			waitForDmToExistReturn: []WaitForDmToExistReturn{
				WaitForDmToExistReturn{
					out: fmt.Sprintf("dm-1,%s", volumeUuid),
					err: nil,
				},
			},

			extractDmFieldValuesReturn: []ExtractDmFieldValuesReturn{
				ExtractDmFieldValuesReturn{
					mpathdOutput: fmt.Sprintf("dm-1,%s", volumeUuid),
					dmFieldValues: map[string]bool{
						"dm-1": true,
					},
				},
			},

			getFullDmPathReturn: []GetFullDmPathReturn{
				GetFullDmPathReturn{
					dmFieldValues: map[string]bool{
						"dm-1": true,
					},
					dmPath: "/dev/dm-1",
					err:    nil,
				},
			},

			expErr:    nil,
			expDMPath: "/dev/dm-1",
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			volumeIdVariations := []string{volumeUuid, volumeNguid}

			fakeExecuter := mocks.NewMockExecuterInterface(mockCtrl)
			fake_helper := mocks.NewMockGetDmsPathHelperInterface(mockCtrl)

			for _, r := range tc.waitForDmToExistReturn {
				fake_helper.EXPECT().WaitForDmToExist(volumeIdVariations, device_connectivity.WaitForMpathRetries,
					device_connectivity.WaitForMpathWaitIntervalSec, device_connectivity.MultipathdWildcardsVolumeIdAndMpath).Return(r.out, r.err)
			}

			for _, r := range tc.extractDmFieldValuesReturn {
				fake_helper.EXPECT().ExtractDmFieldValues(volumeIdVariations, r.mpathdOutput).Return(r.dmFieldValues)
			}

			for _, r := range tc.getFullDmPathReturn {
				fake_helper.EXPECT().GetFullDmPath(r.dmFieldValues, volumeUuid).Return(r.dmPath, r.err)
			}

			helperGeneric := NewOsDeviceConnectivityHelperGenericForTest(fakeExecuter, fake_helper)
			dmPath, err := helperGeneric.GetDmsPath(volumeIdVariations)
			if tc.expErr != nil || tc.expErrType != nil {
				if err == nil {
					t.Fatalf("Expected to fail with error, got success.")
				}
				if tc.expErrType != nil {
					if reflect.TypeOf(err) != tc.expErrType {
						t.Fatalf("Expected error type %v, got different error %v", tc.expErrType, reflect.TypeOf(err))
					}
				} else {
					if err.Error() != tc.expErr.Error() {
						t.Fatalf("Expected error %s, got %s", tc.expErr, err.Error())
					}
				}
			}

			if tc.expDMPath != dmPath {
				t.Fatalf("Expected found device mapper  %v, got %v", tc.expDMPath, dmPath)
			}

		})
	}

}

func TestHelperWaitForDmToExist(t *testing.T) {
	testCases := []struct {
		name         string
		devices      string
		expErr       error
		cmdReturnErr error
	}{
		{
			name:         "Should fail when cmd return error",
			devices:      "",
			cmdReturnErr: fmt.Errorf("error"),
			expErr:       fmt.Errorf("error"),
		},
		{
			name:         "Should return not found error cmd succeed but with no dm.uuid pairs",
			devices:      "",
			cmdReturnErr: nil,
			expErr:       &device_connectivity.MultipathDeviceNotFoundForVolumeError{VolumeId: volumeUuid},
		},
		{
			name:         "Should succeed",
			devices:      fmt.Sprintf("dm-1,%s\ndm-2,%s", volumeUuid, "otherUuid"),
			cmdReturnErr: nil,
			expErr:       nil,
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			volumeIdVariations := []string{volumeUuid, volumeNguid}

			fakeExecuter := mocks.NewMockExecuterInterface(mockCtrl)
			args := []string{"show", "maps", "raw", "format", "%w,%d"}
			fakeExecuter.EXPECT().ExecuteWithTimeout(device_connectivity.TimeOutMultipathdCmd,
				"multipathd", args).Return([]byte(tc.devices), tc.cmdReturnErr)
			helperGeneric := device_connectivity.NewGetDmsPathHelperGeneric(fakeExecuter)
			devices, err := helperGeneric.WaitForDmToExist(volumeIdVariations, 1, 1,
				device_connectivity.MultipathdWildcardsVolumeIdAndMpath)
			if err != nil {
				if err.Error() != tc.expErr.Error() {
					t.Fatalf("Expected error code %s, got %s", tc.expErr, err.Error())
				}
			}
			if tc.devices != devices {
				t.Fatalf("Expected found device mapper  %v, got %v", tc.devices, devices)
			}

		})
	}
}

func TestHelperGetWwnByScsiInq(t *testing.T) {
	testCases := []struct {
		name            string
		cmdReturn       []byte
		expErr          error
		wwn             string
		cmdReturnErr    error
		sgInqExecutable error
		expErrType      reflect.Type
	}{
		{
			name:            "Should fail when sg_Inq is not executable",
			cmdReturn:       []byte(""),
			wwn:             "",
			cmdReturnErr:    nil,
			expErr:          fmt.Errorf("error"),
			sgInqExecutable: fmt.Errorf("error"),
		},
		{
			name:            "Should fail when cmd return error",
			cmdReturn:       []byte(""),
			wwn:             "",
			cmdReturnErr:    fmt.Errorf("error"),
			expErr:          fmt.Errorf("error"),
			sgInqExecutable: nil,
		},
		{
			name:            "Should return error when wwn line not matching the expected pattern",
			cmdReturn:       []byte(fmt.Sprintf("Vendor Specific Identifier Extension: 0xcea5f6\n\t\t\t  [%s]", volumeUuid)),
			wwn:             "",
			cmdReturnErr:    nil,
			expErrType:      reflect.TypeOf(&device_connectivity.ErrorNoRegexWwnMatchInScsiInq{}),
			sgInqExecutable: nil,
		},
		{
			name:            "Should fail when no device found",
			cmdReturn:       []byte(""),
			wwn:             "",
			cmdReturnErr:    nil,
			expErrType:      reflect.TypeOf(&device_connectivity.MultipathDeviceNotFoundForVolumeError{}),
			sgInqExecutable: nil,
		},
		{
			name:            "Should succeed",
			cmdReturn:       []byte(fmt.Sprintf("Vendor Specific Identifier Extension: 0xcea5f6\n\t\t\t  [0x%s]", volumeUuid)),
			wwn:             volumeUuid,
			cmdReturnErr:    nil,
			expErr:          nil,
			sgInqExecutable: nil,
		},
	}
	sgInqCmd := "sg_inq"
	device := "/dev/dm-1"
	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			fakeExecuter := mocks.NewMockExecuterInterface(mockCtrl)
			args := []string{"-p", "0x83", device}
			fakeExecuter.EXPECT().IsExecutable(sgInqCmd).Return(tc.sgInqExecutable)

			if tc.sgInqExecutable == nil {
				fakeExecuter.EXPECT().ExecuteWithTimeout(device_connectivity.TimeOutSgInqCmd, sgInqCmd, args).Return(tc.cmdReturn, tc.cmdReturnErr)
			}

			helperGeneric := device_connectivity.NewOsDeviceConnectivityHelperGeneric(fakeExecuter)
			wwn, err := helperGeneric.GetWwnByScsiInq(device)
			if tc.expErr != nil || tc.expErrType != nil {
				if err == nil {
					t.Fatalf("Expected to fail with error, got success.")
				}
				if tc.expErrType != nil {
					if reflect.TypeOf(err) != tc.expErrType {
						t.Fatalf("Expected error type %v, got different error %v", tc.expErrType, reflect.TypeOf(err))
					}
				} else {
					if err.Error() != tc.expErr.Error() {
						t.Fatalf("Expected error %s, got %s", tc.expErr, err.Error())
					}
				}
			}
			if strings.ToLower(tc.wwn) != strings.ToLower(wwn) {
				t.Fatalf("Expected wwn  %v, got %v", wwn, tc.wwn)
			}

		})
	}
}

type ioutilReadFileReturn struct {
	ReadFileParam string // The param that the IoutilReadDir recive on each call.
	data          []byte
	err           error
}

func TestGetHostsIdByArrayIdentifier(t *testing.T) {
	testCasesIscsi := []struct {
		name                  string
		ioutilReadFileReturns []ioutilReadFileReturn
		arrayIdentifier       string

		expErrType        reflect.Type
		expErr            error
		expHostList       []int
		globReturnMatches []string
		globReturnErr     error
	}{
		{
			name:              "Should fail when FilepathGlob return error",
			arrayIdentifier:   "iqn.1986-03.com.ibm:2145.v7k194.node2",
			globReturnMatches: nil,
			globReturnErr:     fmt.Errorf("error"),
			expErr:            fmt.Errorf("error"),
			expHostList:       nil,
		},
		{
			name:              "Should fail when FilepathGlob return without any hosts target files at all",
			arrayIdentifier:   "iqn.1986-03.com.ibm:2145.v7k194.node2",
			globReturnMatches: nil,
			globReturnErr:     nil,

			expErrType:  reflect.TypeOf(&device_connectivity.ConnectivityIdentifierStorageTargetNotFoundError{}),
			expHostList: nil,
		},
		{
			name: "Should fail when array IQN was not found in target files at all",
			ioutilReadFileReturns: []ioutilReadFileReturn{
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/iscsi_host/host1/device/session1/iscsi_session/session1/targetname",
					data:          []byte("fakeIQN_OTHER"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/iscsi_host/host2/device/session2/iscsi_session/session2/targetname",
					data:          []byte("fakeIQN_OTHER"),
					err:           nil,
				},
			},
			arrayIdentifier: "iqn.1986-03.com.ibm:2145.v7k194.node2",
			globReturnMatches: []string{
				"/sys/class/iscsi_host/host1/device/session1/iscsi_session/session1/targetname",
				"/sys/class/iscsi_host/host2/device/session2/iscsi_session/session2/targetname",
			},
			globReturnErr: nil,

			expErrType:  reflect.TypeOf(&device_connectivity.ConnectivityIdentifierStorageTargetNotFoundError{}),
			expHostList: nil,
		},
		{
			name: "Should fail when array IQN found but hostX where X is not int",
			ioutilReadFileReturns: []ioutilReadFileReturn{
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/iscsi_host/hostX/device/session1/iscsi_session/session1/targetname",
					data:          []byte("fakeIQN"),
					err:           nil,
				},
			},
			arrayIdentifier: "iqn.1986-03.com.ibm:2145.v7k194.node2",

			globReturnMatches: []string{
				"/sys/class/iscsi_host/hostX/device/session1/iscsi_session/session1/targetname",
			},
			globReturnErr: nil,

			expErrType:  reflect.TypeOf(&device_connectivity.ConnectivityIdentifierStorageTargetNotFoundError{}),
			expHostList: nil,
		},

		{
			name: "Should succeed to find host1 and host2 for the array IQN (while host3 is not from this IQN and also host666 fail ignore)",
			ioutilReadFileReturns: []ioutilReadFileReturn{
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/iscsi_host/host1/device/session1/iscsi_session/session1/targetname",
					data:          []byte("iqn.1986-03.com.ibm:2145.v7k194.node2"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/iscsi_host/host2/device/session1/iscsi_session/session1/targetname",
					data:          []byte("iqn.1986-03.com.ibm:2145.v7k194.node2"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/iscsi_host/host3/device/session1/iscsi_session/session1/targetname",
					data:          []byte("fakeIQN_OTHER"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/iscsi_host/host666/device/session1/iscsi_session/session1/targetname",
					data:          nil,
					err:           fmt.Errorf("error"),
				},
			},
			arrayIdentifier: "iqn.1986-03.com.ibm:2145.v7k194.node2",

			globReturnMatches: []string{
				"/sys/class/iscsi_host/host1/device/session1/iscsi_session/session1/targetname",
				"/sys/class/iscsi_host/host2/device/session1/iscsi_session/session1/targetname",
				"/sys/class/iscsi_host/host3/device/session1/iscsi_session/session1/targetname",
				"/sys/class/iscsi_host/host666/device/session1/iscsi_session/session1/targetname",
			},
			globReturnErr: nil,

			expErrType:  nil,
			expHostList: []int{1, 2},
		},
	}

	for _, tc := range testCasesIscsi {

		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			fakeExecuter := mocks.NewMockExecuterInterface(mockCtrl)

			fakeExecuter.EXPECT().FilepathGlob(device_connectivity.IscsiHostRexExPath).Return(tc.globReturnMatches, tc.globReturnErr)

			var mcalls []*gomock.Call
			for _, r := range tc.ioutilReadFileReturns {
				call := fakeExecuter.EXPECT().IoutilReadFile(r.ReadFileParam).Return(r.data, r.err)
				mcalls = append(mcalls, call)
			}
			gomock.InOrder(mcalls...)

			helperGeneric := device_connectivity.NewOsDeviceConnectivityHelperGeneric(fakeExecuter)

			returnHostList, err := helperGeneric.GetHostsIdByArrayIdentifier(tc.arrayIdentifier)
			if tc.expErr != nil || tc.expErrType != nil {
				if err == nil {
					t.Fatalf("Expected to fail with error, got success.")
				}
				if tc.expErrType != nil {
					if reflect.TypeOf(err) != tc.expErrType {
						t.Fatalf("Expected error type %v, got different error %v", tc.expErrType, reflect.TypeOf(err))
					}
				} else {
					if err.Error() != tc.expErr.Error() {
						t.Fatalf("Expected error code %s, got %s", tc.expErr, err.Error())
					}
				}
			}

			if len(tc.expHostList) == 0 && len(returnHostList) == 0 {
				return
			} else if !reflect.DeepEqual(returnHostList, tc.expHostList) {
				t.Fatalf("Expected found hosts dirs %v, got %v", tc.expHostList, returnHostList)
			}

		})
	}

	testCasesFc := []struct {
		name                  string
		ioutilReadFileReturns []ioutilReadFileReturn
		arrayIdentifier       string

		expErrType        reflect.Type
		expErr            error
		expHostList       []int
		globReturnMatches []string
		globReturnErr     error
	}{
		{
			name:              "Should fail when FilepathGlob return error",
			arrayIdentifier:   "fakeWWN",
			globReturnMatches: nil,
			globReturnErr:     fmt.Errorf("error"),
			expErr:            fmt.Errorf("error"),
			expHostList:       nil,
		},
		{
			name:              "Should fail when FilepathGlob return without any hosts target files at all",
			arrayIdentifier:   "fakeWWN",
			globReturnMatches: nil,
			globReturnErr:     nil,

			expErrType:  reflect.TypeOf(&device_connectivity.ConnectivityIdentifierStorageTargetNotFoundError{}),
			expHostList: nil,
		},
		{
			name: "Should fail when all values are not match",
			ioutilReadFileReturns: []ioutilReadFileReturn{
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-3:0-0/port_name",
					data:          []byte("fakeWWN_other"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-4:0-0/port_name",
					data:          []byte("fakeWWN_other"),
					err:           nil,
				},
			},
			arrayIdentifier: "fakeWWN",
			globReturnMatches: []string{
				"/sys/class/fc_remote_ports/rport-3:0-0/port_name",
				"/sys/class/fc_remote_ports/rport-4:0-0/port_name",
			},
			globReturnErr: nil,

			expErrType:  reflect.TypeOf(&device_connectivity.ConnectivityIdentifierStorageTargetNotFoundError{}),
			expHostList: nil,
		},

		{
			name: "Should succeed to find host33 and host34(host 35 offline, hott36 return error)",
			ioutilReadFileReturns: []ioutilReadFileReturn{
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-33:0-0/port_name",
					data:          []byte("fakeWWN"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-34:0-0/port_name",
					data:          []byte("0xfakeWWN"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-35:0-0/port_name",
					data:          []byte("fakeWWN_other"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-36:0-0/port_name",
					data:          nil,
					err:           fmt.Errorf("error"),
				},
			},
			arrayIdentifier: "fakeWWN",

			globReturnMatches: []string{
				"/sys/class/fc_remote_ports/rport-33:0-0/port_name",
				"/sys/class/fc_remote_ports/rport-34:0-0/port_name",
				"/sys/class/fc_remote_ports/rport-35:0-0/port_name",
				"/sys/class/fc_remote_ports/rport-36:0-0/port_name",
			},
			globReturnErr: nil,

			expErrType:  nil,
			expHostList: []int{33, 34},
		},

		{
			name: "Should succeed to find host5 and host6",
			ioutilReadFileReturns: []ioutilReadFileReturn{
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-5:0-0/port_name",
					data:          []byte("0xfakeWWN"),
					err:           nil,
				},
				ioutilReadFileReturn{
					ReadFileParam: "/sys/class/fc_remote_ports/rport-6:0-0/port_name",
					data:          []byte("fakeWWN"),
					err:           nil,
				},
			},
			arrayIdentifier: "fakeWWN",

			globReturnMatches: []string{
				"/sys/class/fc_remote_ports/rport-5:0-0/port_name",
				"/sys/class/fc_remote_ports/rport-6:0-0/port_name",
			},
			globReturnErr: nil,

			expErrType:  nil,
			expHostList: []int{5, 6},
		},
	}

	for _, tc := range testCasesFc {

		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			fakeExecuter := mocks.NewMockExecuterInterface(mockCtrl)

			fakeExecuter.EXPECT().FilepathGlob(device_connectivity.FcHostSysfsPath).Return(tc.globReturnMatches, tc.globReturnErr)

			var mcalls []*gomock.Call
			for _, r := range tc.ioutilReadFileReturns {
				call := fakeExecuter.EXPECT().IoutilReadFile(r.ReadFileParam).Return(r.data, r.err)
				mcalls = append(mcalls, call)
			}
			gomock.InOrder(mcalls...)

			helperGeneric := device_connectivity.NewOsDeviceConnectivityHelperGeneric(fakeExecuter)

			returnHostList, err := helperGeneric.GetHostsIdByArrayIdentifier(tc.arrayIdentifier)
			if tc.expErr != nil || tc.expErrType != nil {
				if err == nil {
					t.Fatalf("Expected to fail with error, got success.")
				}
				if tc.expErrType != nil {
					if reflect.TypeOf(err) != tc.expErrType {
						t.Fatalf("Expected error type %v, got different error %v", tc.expErrType, reflect.TypeOf(err))
					}
				} else {
					if err.Error() != tc.expErr.Error() {
						t.Fatalf("Expected error code %s, got %s", tc.expErr, err.Error())
					}
				}
			}

			if len(tc.expHostList) == 0 && len(returnHostList) == 0 {
				return
			} else if !reflect.DeepEqual(returnHostList, tc.expHostList) {
				t.Fatalf("Expected found hosts dirs %v, got %v", tc.expHostList, returnHostList)
			}

		})
	}
}

func TestIsVolumePathMatchesVolumeId(t *testing.T) {
	testCases := []struct {
		name                        string
		volumeUuid                  string
		volumePath                  string
		mpathdOutput                string
		mpathdOutputErr             error
		mpathDeviceName             string
		mpathDeviceNameErr          error
		isDmName                    bool
		volumeIdByVolumePath        string
		matchingVolumeIdErr         error
		isVolumePathMatchesVolumeId bool
	}{
		{
			name:                        "success",
			volumeUuid:                  "volumeUuid",
			volumePath:                  "/path",
			mpathDeviceName:             "fakeMpathDevice",
			isDmName:                    true,
			mpathdOutput:                "fakeMpathDevice 64905684095684",
			volumeIdByVolumePath:        volumeUuid,
			isVolumePathMatchesVolumeId: true,
		},
		{
			name:            "fail when trying to get mpath output",
			volumeUuid:      "volumeUuid",
			volumePath:      "/path",
			mpathDeviceName: "fakeMpathDevice",
			isDmName:        true,
			mpathdOutputErr: errors.New("failed in getting mpath output"),
		},
		{
			name:                        "fail when trying to get mpath device name",
			volumeUuid:                  "volumeUuid",
			volumePath:                  "/path",
			mpathDeviceNameErr:          errors.New("failed in getting mpath device name"),
			isVolumePathMatchesVolumeId: false,
		},
		{
			name:                        "fail when trying to match volume id to mpath name",
			volumeUuid:                  "volumeUuid",
			volumePath:                  "/path",
			mpathDeviceName:             "fakeMpathDevice",
			isDmName:                    true,
			mpathdOutput:                "fakeMpathDevice 64905684095684",
			matchingVolumeIdErr:         errors.New("failed in matching volume id to mpath name"),
			isVolumePathMatchesVolumeId: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			volumeIdVariations := []string{volumeUuid, volumeNguid}

			mockOsDeviceConHelper := mocks.NewMockOsDeviceConnectivityHelperInterface(mockCtrl)
			fakeExecuter := mocks.NewMockExecuterInterface(mockCtrl)
			o := NewOsDeviceConnectivityHelperScsiGenericForTest(fakeExecuter, mockOsDeviceConHelper, nil)

			mockOsDeviceConHelper.EXPECT().GetVolumeIdVariations(tc.volumeUuid).Return(volumeIdVariations)
			mockOsDeviceConHelper.EXPECT().GetMpathDeviceName(tc.volumePath).Return(tc.mpathDeviceName, tc.mpathDeviceNameErr)
			if tc.mpathDeviceName != "" {
				mockOsDeviceConHelper.EXPECT().IsDmName(tc.mpathDeviceName).Return(tc.isDmName)
				mockOsDeviceConHelper.EXPECT().GetMpathdOutputForVolume(volumeIdVariations,
					device_connectivity.MultipathdWildcardsMpathNameAndVolumeId).Return(tc.mpathdOutput, tc.mpathdOutputErr)
			}
			if tc.mpathdOutput != "" {
				mockOsDeviceConHelper.EXPECT().GetMpathVolumeId(
					tc.mpathdOutput, tc.mpathDeviceName, device_connectivity.DevMapperPath).Return(
					tc.volumeIdByVolumePath, tc.matchingVolumeIdErr)
			}
			if tc.volumeIdByVolumePath != "" {
				mockOsDeviceConHelper.EXPECT().IsAnyVariationInMpathVolumeId(tc.volumeIdByVolumePath, volumeIdVariations).Return(
					tc.isVolumePathMatchesVolumeId)
			}
			isVolumePathMatchesVolumeId, err := o.IsVolumePathMatchesVolumeId(tc.volumeUuid, tc.volumePath)

			if isVolumePathMatchesVolumeId != tc.isVolumePathMatchesVolumeId {
				t.Fatalf("wrong volumestats: expected %v, got %v", tc.isVolumePathMatchesVolumeId, isVolumePathMatchesVolumeId)
			}
			if tc.mpathdOutputErr != nil {
				assertExpectedError(t, tc.mpathdOutputErr, err)
			} else if tc.mpathDeviceNameErr != nil {
				assertExpectedError(t, tc.mpathDeviceNameErr, err)
			} else {
				assertExpectedError(t, tc.matchingVolumeIdErr, err)
			}

		})
	}
}

func assertExpectedError(t *testing.T, expectedError error, responseErr error) {
	if expectedError != responseErr {
		t.Fatalf("wrong error: expected %v, got %v", expectedError, responseErr)
	}
}
