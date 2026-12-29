/*
Copyright 2024 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

import (
	"encoding/binary"
	"reflect"
	"sync"
	"testing"
	"unsafe"

	"gotest.tools/v3/assert"
)

func Test_MinSize(t *testing.T) {
	assert.Equal(t, MinSize(), int(unsafe.Sizeof(sharedRegionT{})))
}

// TestSharedRegionTLayoutMatchesCABI locks sharedRegionT's field offsets to
// libvgpu's C `shared_region_t` (multiprocess_memory_limit.h), computed with
// C's offsetof on linux/amd64 glibc (sizeof(sem_t) == 32 there). MinSize only
// checks the total size, which is not enough: two structs can have the same
// total size while individual fields sit at different offsets, in which case
// CastSpec would silently read the wrong bytes for every field after the
// first mismatch. If this test fails, the Go mirror has drifted from the C
// struct and needs to be brought back in line with it, not just have this
// test's expectations bumped.
func TestSharedRegionTLayoutMatchesCABI(t *testing.T) {
	var s sharedRegionT
	cases := []struct {
		field string
		got   uintptr
		want  uintptr
	}{
		{"initializedFlag", unsafe.Offsetof(s.initializedFlag), 0},
		{"majorVersion", unsafe.Offsetof(s.majorVersion), 4},
		{"minorVersion", unsafe.Offsetof(s.minorVersion), 8},
		{"smInitFlag", unsafe.Offsetof(s.smInitFlag), 12},
		{"ownerPid", unsafe.Offsetof(s.ownerPid), 16},
		{"sem", unsafe.Offsetof(s.sem), 24},
		{"num", unsafe.Offsetof(s.num), 56},
		{"uuids", unsafe.Offsetof(s.uuids), 64},
		{"limit", unsafe.Offsetof(s.limit), 1600},
		{"smLimit", unsafe.Offsetof(s.smLimit), 1728},
		{"procs", unsafe.Offsetof(s.procs), 1856},
		{"procnum", unsafe.Offsetof(s.procnum), 2008896},
		{"utilizationSwitch", unsafe.Offsetof(s.utilizationSwitch), 2008900},
		{"recentKernel", unsafe.Offsetof(s.recentKernel), 2008904},
		{"priority", unsafe.Offsetof(s.priority), 2008908},
		{"lastKernelTime", unsafe.Offsetof(s.lastKernelTime), 2008912},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("field %s at offset %d, want %d (libvgpu shared_region_t layout has drifted)", c.field, c.got, c.want)
		}
	}
	assert.Equal(t, int(unsafe.Sizeof(s)), 2008952)
}

// TestLimitRefusalsLayoutMatchesC locks the offset of HAMi-core 1.3's
// limit_refusals array: after shared_region_t of 1.2 (2008952 bytes) and the
// 8-byte reserved_tail.
func TestLimitRefusalsLayoutMatchesC(t *testing.T) {
	assert.Equal(t, int(limitRefusalsOffset), 2008960)
}

func TestDeviceMemoryLimitRefusals(t *testing.T) {
	newSize := int(limitRefusalsOffset) + maxDevices*8

	for _, size := range []int{MinSize(), MinSize() + 1, newSize - 1} {
		data := make([]byte, size)
		_, ok := CastSpec(data).DeviceMemoryLimitRefusals(0)
		assert.Assert(t, !ok, "a %d-byte file has no refusal counters", size)
	}

	// A distinct count in every slot, so reading one slot for all devices or
	// the wrong stride gives a wrong value for some device.
	data := make([]byte, newSize+1)
	for i := range maxDevices {
		binary.LittleEndian.PutUint64(data[int(limitRefusalsOffset)+i*8:], uint64(100+i))
	}
	spec := CastSpec(data)
	for name, s := range map[string]Spec{
		"cast":             spec,
		"snapshot":         spec.Snapshot(),
		"withoutProcesses": spec.WithoutProcesses([]int32{1}),
	} {
		for i := range maxDevices {
			got, ok := s.DeviceMemoryLimitRefusals(i)
			assert.Assert(t, ok, "%s device %d", name, i)
			assert.Equal(t, got, uint64(100+i), "%s device %d", name, i)
		}
	}
	for _, idx := range []int{-1, maxDevices} {
		_, ok := spec.DeviceMemoryLimitRefusals(idx)
		assert.Assert(t, !ok, "device %d is out of range", idx)
	}
}

func Test_CastSpec(t *testing.T) {
	data := make([]byte, MinSize())
	spec := CastSpec(data)
	assert.Assert(t, spec.sr != nil)
}

func Test_DeviceMax(t *testing.T) {
	tests := []struct {
		name string
		args *Spec
		want int
	}{
		{
			name: "device max is 8",
			args: &Spec{
				sr: &sharedRegionT{
					num: 8,
				},
			},
			want: maxDevices,
		},
		{
			name: "device max is 16",
			args: &Spec{
				sr: &sharedRegionT{
					num: 16,
				},
			},
			want: maxDevices,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := Spec{}
			result := s.DeviceMax()
			if result != test.want {
				t.Errorf("DeviceMax is %d, want is %d", result, test.want)
			}
		})
	}
}

func Test_DeviceNum(t *testing.T) {
	tests := []struct {
		name string
		args *Spec
		want int
	}{
		{
			name: "device num is 2",
			args: &Spec{
				sr: &sharedRegionT{
					num: 2,
				},
			},
			want: int(2),
		},
		{
			name: "device num is 4",
			args: &Spec{
				sr: &sharedRegionT{
					num: 4,
				},
			},
			want: int(4),
		},
		{
			name: "num larger than maxDevices is clamped",
			args: &Spec{
				sr: &sharedRegionT{
					num: 9999,
				},
			},
			want: maxDevices,
		},
		{
			name: "high-bit uint64 num is clamped not negative",
			args: &Spec{
				sr: &sharedRegionT{
					num: 0x8000000000000001,
				},
			},
			want: maxDevices,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := Spec{
				sr: &sharedRegionT{
					num: test.args.sr.num,
				},
			}
			result := s.DeviceNum()
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_DeviceMemoryContextSize(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want uint64
	}{
		{
			name: "device memory context size for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										contextSize: 100,
									},
									{
										contextSize: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										contextSize: 100,
									},
									{
										contextSize: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(200),
		},
		{
			name: "device memory context size for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(1),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										contextSize: 100,
									},
									{
										contextSize: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										contextSize: 100,
									},
									{
										contextSize: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(400),
		},
		{
			name: "dead slot within procnum is excluded",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{{
									contextSize: 200,
								}},
							},
							{
								status: 0,
								used: [16]deviceMemory{{
									contextSize: 999,
								}},
							},
						},
					},
				},
			},
			want: uint64(200),
		},
		{
			name: "negative procnum is clamped to zero",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: -1,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{{
									contextSize: 500,
								}},
							},
						},
					},
				},
			},
			want: uint64(0),
		},
		{
			name: "oversized procnum is clamped to len(procs)",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 9999,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{{
									contextSize: 300,
								}},
							},
						},
					},
				},
			},
			want: uint64(300),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceMemoryContextSize(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_DeviceMemoryModuleSize(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want uint64
	}{
		{
			name: "device memory module size for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										moduleSize: 100,
									},
									{
										moduleSize: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										moduleSize: 100,
									},
									{
										moduleSize: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(200),
		},
		{
			name: "device memory module size for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(1),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										moduleSize: 100,
									},
									{
										moduleSize: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										moduleSize: 100,
									},
									{
										moduleSize: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(400),
		},
		{
			name: "dead slot within procnum is excluded",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{status: 1, used: [16]deviceMemory{{moduleSize: 150}}},
							{status: 0, used: [16]deviceMemory{{moduleSize: 999}}},
						},
					},
				},
			},
			want: uint64(150),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceMemoryModuleSize(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_DeviceMemoryBufferSize(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want uint64
	}{
		{
			name: "dead slot within procnum is excluded",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{status: 1, used: [16]deviceMemory{{bufferSize: 400}}},
							{status: 0, used: [16]deviceMemory{{bufferSize: 999}}},
						},
					},
				},
			},
			want: uint64(400),
		},
		{
			name: "device memory buffer size for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										bufferSize: 100,
									},
									{
										bufferSize: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										bufferSize: 100,
									},
									{
										bufferSize: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(200),
		},
		{
			name: "device memory buffer size for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(1),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										bufferSize: 100,
									},
									{
										bufferSize: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										bufferSize: 100,
									},
									{
										bufferSize: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(400),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceMemoryBufferSize(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_DeviceMemoryOffset(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want uint64
	}{
		{
			name: "device memory offset for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										offset: 100,
									},
									{
										offset: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										offset: 100,
									},
									{
										offset: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(200),
		},
		{
			name: "device memory offset for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(1),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										offset: 100,
									},
									{
										offset: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										offset: 100,
									},
									{
										offset: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(400),
		},
		{
			name: "dead slot within procnum is excluded",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{status: 1, used: [16]deviceMemory{{offset: 100}}},
							{status: 0, used: [16]deviceMemory{{offset: 999}}},
						},
					},
				},
			},
			want: uint64(100),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceMemoryOffset(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_DeviceMemoryTotal(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want uint64
	}{
		{
			name: "device memory total for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										total: 100,
									},
									{
										total: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										total: 100,
									},
									{
										total: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(200),
		},
		{
			name: "device memory total for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(1),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								used: [16]deviceMemory{
									{
										total: 100,
									},
									{
										total: 200,
									},
								},
							},
							{
								status: 1,
								used: [16]deviceMemory{
									{
										total: 100,
									},
									{
										total: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(400),
		},
		{
			name: "dead slot within procnum is excluded",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{status: 1, used: [16]deviceMemory{{total: 512}}},
							{status: 0, used: [16]deviceMemory{{total: 999}}},
						},
					},
				},
			},
			want: uint64(512),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceMemoryTotal(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_DeviceSmUtil(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want uint64
	}{
		{
			name: "device sm util for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								deviceUtil: [16]deviceUtilization{
									{
										smUtil: 100,
									},
									{
										smUtil: 200,
									},
								},
							},
							{
								status: 1,
								deviceUtil: [16]deviceUtilization{
									{
										smUtil: 100,
									},
									{
										smUtil: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(200),
		},
		{
			name: "device sm util for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(1),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{
								status: 1,
								deviceUtil: [16]deviceUtilization{
									{
										smUtil: 100,
									},
									{
										smUtil: 200,
									},
								},
							},
							{
								status: 1,
								deviceUtil: [16]deviceUtilization{
									{
										smUtil: 100,
									},
									{
										smUtil: 200,
									},
								},
							},
						},
					},
				},
			},
			want: uint64(400),
		},
		{
			name: "dead slot within procnum is excluded",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: int(0),
				spec: &Spec{
					sr: &sharedRegionT{
						procnum: 2,
						procs: [1024]shrregProcSlotT{
							{status: 1, deviceUtil: [16]deviceUtilization{{smUtil: 60}}},
							{status: 0, deviceUtil: [16]deviceUtilization{{smUtil: 999}}},
						},
					},
				},
			},
			want: uint64(60),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceSmUtil(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_SetDeviceSmLimit(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			l    uint64
			spec *Spec
		}
		want [16]uint64
	}{
		{
			name: "set device sm limit to 300",
			args: struct {
				l    uint64
				spec *Spec
			}{
				l: uint64(300),
				spec: &Spec{
					sr: &sharedRegionT{
						num:     2,
						smLimit: [16]uint64{},
					},
				},
			},
			want: [16]uint64{300, 300},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			s.SetDeviceSmLimit(test.args.l)
			result := test.args.spec.sr.smLimit
			assert.DeepEqual(t, result, test.want)
		})
	}

	t.Run("num larger than maxDevices does not panic", func(t *testing.T) {
		s := &Spec{sr: &sharedRegionT{num: 9999, smLimit: [16]uint64{}}}
		s.SetDeviceSmLimit(500)
		want := [16]uint64{500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500}
		assert.DeepEqual(t, s.sr.smLimit, want)
	})
}

func Test_IsValidUUID(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want bool
	}{
		{
			name: "set valid uuid",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: 0,
				spec: &Spec{
					sr: &sharedRegionT{
						uuids: [16]uuid{
							{
								uuid: [96]byte{
									1,
								},
							},
						},
					},
				},
			},
			want: true,
		},
		{
			name: "set invalid uuid",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: 0,
				spec: &Spec{
					sr: &sharedRegionT{
						uuids: [16]uuid{
							{
								uuid: [96]byte{
									0,
								},
							},
						},
					},
				},
			},
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.IsValidUUID(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_DeviceUUID(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want string
	}{
		{
			name: "device uuid for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: 0,
				spec: &Spec{
					sr: &sharedRegionT{
						uuids: [16]uuid{
							{
								uuid: [96]byte{
									'a', '1', 'b', '2',
								},
							},
						},
					},
				},
			},
			want: "a1b2",
		},
		{
			name: "device uuid for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: 1,
				spec: &Spec{
					sr: &sharedRegionT{
						uuids: [16]uuid{
							{
								uuid: [96]byte{
									'a', '1', 'b', '2',
								},
							},
							{
								uuid: [96]byte{
									'c', '3', 'd', '4',
								},
							},
						},
					},
				},
			},
			want: "c3d4",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceUUID(test.args.idx)
			assert.Equal(t, result[:4], test.want)
		})
	}
}

func Test_DeviceMemoryLimit(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			idx  int
			spec *Spec
		}
		want uint64
	}{
		{
			name: "device memory limit for idx 0",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: 0,
				spec: &Spec{
					sr: &sharedRegionT{
						limit: [16]uint64{
							100,
						},
					},
				},
			},
			want: uint64(100),
		},
		{
			name: "device memory limit for idx 1",
			args: struct {
				idx  int
				spec *Spec
			}{
				idx: 1,
				spec: &Spec{
					sr: &sharedRegionT{
						limit: [16]uint64{
							100, 200,
						},
					},
				},
			},
			want: uint64(200),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			result := s.DeviceMemoryLimit(test.args.idx)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_SetDeviceMemoryLimit(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			l    uint64
			spec *Spec
		}
		want [16]uint64
	}{
		{
			name: "set device memory limit to 1024",
			args: struct {
				l    uint64
				spec *Spec
			}{
				l: uint64(1024),
				spec: &Spec{
					sr: &sharedRegionT{
						num: 1,
					},
				},
			},
			want: [16]uint64{1024},
		},
		{
			name: "set device memory limit to 2048",
			args: struct {
				l    uint64
				spec *Spec
			}{
				l: uint64(2048),
				spec: &Spec{
					sr: &sharedRegionT{
						num: 2,
					},
				},
			},
			want: [16]uint64{2048, 2048},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			s.SetDeviceMemoryLimit(test.args.l)
			result := test.args.spec.sr.limit
			assert.DeepEqual(t, result, test.want)
		})
	}

	t.Run("num larger than maxDevices does not panic", func(t *testing.T) {
		s := &Spec{sr: &sharedRegionT{num: 9999}}
		s.SetDeviceMemoryLimit(750)
		want := [16]uint64{750, 750, 750, 750, 750, 750, 750, 750, 750, 750, 750, 750, 750, 750, 750, 750}
		assert.DeepEqual(t, s.sr.limit, want)
	})
}

func Test_LastKernelTime(t *testing.T) {
	tests := []struct {
		name string
		args *Spec
		want int64
	}{
		{
			name: "last kernel time",
			args: &Spec{
				sr: &sharedRegionT{
					lastKernelTime: int64(1234),
				},
			},
			want: int64(1234),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args
			result := s.LastKernelTime()
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_GetPriority(t *testing.T) {
	tests := []struct {
		name string
		args Spec
		want int
	}{
		{
			name: "get priority",
			args: Spec{
				sr: &sharedRegionT{
					priority: int32(1),
				},
			},
			want: int(1),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args
			result := s.GetPriority()
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_GetRecentKernel(t *testing.T) {
	tests := []struct {
		name string
		args Spec
		want int32
	}{
		{
			name: "get recent kernel",
			args: Spec{
				sr: &sharedRegionT{
					recentKernel: int32(1234),
				},
			},
			want: int32(1234),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args
			result := s.GetRecentKernel()
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_SetRecentKernel(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			v    int32
			spec Spec
		}
		want int32
	}{
		{
			name: "get recent kernel",
			args: struct {
				v    int32
				spec Spec
			}{
				v: int32(1111),
				spec: Spec{
					sr: &sharedRegionT{},
				},
			},
			want: int32(1111),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := test.args.spec
			s.SetRecentKernel(test.args.v)
			result := test.args.spec.sr.recentKernel
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_GetUtilizationSwitch(t *testing.T) {
	tests := []struct {
		name string
		args Spec
		want int32
	}{
		{
			name: "get utilization switch",
			args: Spec{
				sr: &sharedRegionT{
					utilizationSwitch: int32(1234),
				},
			},
			want: int32(1234),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := test.args.GetUtilizationSwitch()
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_SetUtilizationSwitch(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			v    int32
			spec Spec
		}
		want int32
	}{
		{
			name: "set utilization switch",
			args: struct {
				v    int32
				spec Spec
			}{
				v: int32(3333),
				spec: Spec{
					sr: &sharedRegionT{},
				},
			},
			want: int32(3333),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.args.spec.SetUtilizationSwitch(test.args.v)
			result := test.args.spec.sr.utilizationSwitch
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_ConcurrentAtomicAccess(t *testing.T) {
	data := make([]byte, unsafe.Sizeof(sharedRegionT{}))
	sr := (*sharedRegionT)(unsafe.Pointer(&data[0]))
	sr.num = 4

	s := Spec{sr: sr}

	var wg sync.WaitGroup
	goroutines := 50
	iterations := 200

	for i := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range iterations {
				val := uint64(id*iterations + j)
				s.SetDeviceMemoryLimit(val)
				s.SetDeviceSmLimit(val)
				s.SetRecentKernel(int32(j))
				s.SetUtilizationSwitch(int32(j))

				_ = s.DeviceMemoryLimit(0)
				_ = s.DeviceMemoryLimit(1)
				_ = s.GetRecentKernel()
				_ = s.GetUtilizationSwitch()
				_ = s.LastKernelTime()
			}
		}(i)
	}

	wg.Wait()
}

func TestSpec_CorruptProcnumIsClamped(t *testing.T) {
	tests := []struct {
		name     string
		procnum  int32
		expected uint64
	}{
		// Negative procnum clamps to 0 active slots, so nothing is summed.
		{name: "negative procnum", procnum: -5, expected: 0},
		// procnum larger than the backing array clamps to its length; only the
		// single populated slot contributes.
		{name: "procnum over backing array", procnum: 2000, expected: 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := &sharedRegionT{num: 2, procnum: tt.procnum}
			sr.procs[0].status = 1
			sr.procs[0].used[0].total = 100
			sr.procs[0].deviceUtil[0].smUtil = 100
			s := Spec{sr: sr}
			// A corrupt procnum must never panic the slice bound.
			assert.Equal(t, tt.expected, s.DeviceMemoryTotal(0))
			assert.Equal(t, tt.expected, s.DeviceSmUtil(0))
		})
	}
}

func TestSpec_BusyProcesses(t *testing.T) {
	sr := &sharedRegionT{num: 2, procnum: 5}
	sr.procs[0] = shrregProcSlotT{pid: 10, status: 1}
	sr.procs[0].used[1].total = 100
	sr.procs[1] = shrregProcSlotT{pid: 20, status: 1}
	sr.procs[1].deviceUtil[0].smUtil = 30
	sr.procs[2] = shrregProcSlotT{pid: 30, status: 1} // no context yet
	sr.procs[3] = shrregProcSlotT{pid: 40, status: 0} // exited normally
	sr.procs[3].used[0].total = 100
	sr.procs[4] = shrregProcSlotT{pid: 0, status: 1} // pid not set
	sr.procs[4].used[0].total = 100
	sr.procs[5] = shrregProcSlotT{pid: 60, status: 1} // beyond procnum
	sr.procs[5].used[0].total = 100
	got := Spec{sr: sr}.BusyProcesses()
	if !reflect.DeepEqual(got, []int32{10, 20}) {
		t.Errorf("BusyProcesses() = %v, want [10 20]", got)
	}
}

// WithoutProcesses leaves the listed slots out of every total and keeps the
// shared region and the original Spec unchanged.
func TestSpec_WithoutProcesses(t *testing.T) {
	sr := &sharedRegionT{num: 1, procnum: 3}
	set := func(i int, pid, status int32, v uint64) {
		sr.procs[i].pid = pid
		sr.procs[i].status = status
		sr.procs[i].used[0] = deviceMemory{contextSize: v, moduleSize: v, bufferSize: v, offset: v, total: v}
		sr.procs[i].deviceUtil[0].smUtil = v
	}
	set(0, 10, 1, 1)
	set(1, 20, 1, 10)
	set(2, 30, 0, 100)
	s := Spec{sr: sr}
	w := s.WithoutProcesses([]int32{20, 99})
	for name, got := range map[string][2]uint64{
		"context": {w.DeviceMemoryContextSize(0), s.DeviceMemoryContextSize(0)},
		"module":  {w.DeviceMemoryModuleSize(0), s.DeviceMemoryModuleSize(0)},
		"buffer":  {w.DeviceMemoryBufferSize(0), s.DeviceMemoryBufferSize(0)},
		"offset":  {w.DeviceMemoryOffset(0), s.DeviceMemoryOffset(0)},
		"total":   {w.DeviceMemoryTotal(0), s.DeviceMemoryTotal(0)},
		"sm util": {w.DeviceSmUtil(0), s.DeviceSmUtil(0)},
	} {
		if got != [2]uint64{1, 11} {
			t.Errorf("%s: without = %d, original = %d; want 1 and 11", name, got[0], got[1])
		}
	}
	if sr.procs[1].status != 1 {
		t.Error("WithoutProcesses changed the shared region")
	}
}

func TestSpec_WithoutProcessesPreservesPreviousExclusions(t *testing.T) {
	sr := &sharedRegionT{num: 1, procnum: 3}
	sr.procs[0] = shrregProcSlotT{pid: 10, status: 1}
	sr.procs[0].used[0].total = 1
	sr.procs[0].deviceUtil[0].smUtil = 1
	sr.procs[1] = shrregProcSlotT{pid: 20, status: 1}
	sr.procs[1].used[0].total = 10
	sr.procs[1].deviceUtil[0].smUtil = 10
	sr.procs[2] = shrregProcSlotT{pid: 30, status: 1}
	sr.procs[2].used[0].total = 100
	sr.procs[2].deviceUtil[0].smUtil = 100

	first := Spec{sr: sr}.WithoutProcesses([]int32{10})
	second := first.WithoutProcesses([]int32{20})

	if got := first.DeviceMemoryTotal(0); got != 110 {
		t.Errorf("first total = %d, want 110", got)
	}
	if got := second.DeviceMemoryTotal(0); got != 100 {
		t.Errorf("chained total = %d, want 100", got)
	}
	if got := second.DeviceSmUtil(0); got != 100 {
		t.Errorf("chained sm util = %d, want 100", got)
	}
}

// Snapshot freezes the process slots; later writes to the region do not change
// its totals, and WithoutProcesses keeps the frozen slots.
func TestSpec_Snapshot(t *testing.T) {
	sr := &sharedRegionT{num: 1, procnum: 2}
	sr.procs[0] = shrregProcSlotT{pid: 10, status: 1}
	sr.procs[0].used[0].total = 100
	sr.procs[1] = shrregProcSlotT{pid: 20, status: 1}
	sr.procs[1].used[0].total = 1000
	live := Spec{sr: sr}
	snap := live.Snapshot()
	sr.procs[0].used[0].total = 500
	sr.procs[1].used[0].total = 3000
	sr.procnum = 1
	if got := snap.DeviceMemoryTotal(0); got != 1100 {
		t.Errorf("snapshot total = %d, want 1100", got)
	}
	if got := snap.WithoutProcesses([]int32{20}).DeviceMemoryTotal(0); got != 100 {
		t.Errorf("snapshot without 20 = %d, want 100", got)
	}
	if got := live.DeviceMemoryTotal(0); got != 500 {
		t.Errorf("live total = %d, want 500", got)
	}
	empty := Spec{sr: &sharedRegionT{}}.Snapshot()
	if got := empty.DeviceMemoryTotal(0); got != 0 {
		t.Errorf("empty snapshot total = %d, want 0", got)
	}
}
