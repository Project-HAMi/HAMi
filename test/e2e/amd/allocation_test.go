/*
Copyright 2026 The HAMi Authors.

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

package e2e

import "testing"

func TestParseAllocation(t *testing.T) {
	got, err := parseAllocation("u1,AMDGPU,1000,25:u2,AMDGPU,2048,50:;u3,AMDGPU,1,1:;")
	if err != nil {
		t.Fatal(err)
	}
	want := []allocated{{"u1", 1000, 25}, {"u2", 2048, 50}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, want %v (first container only)", got, want)
	}
	if _, err := parseAllocation("u1,AMDGPU,1000"); err == nil {
		t.Fatal("a device with fewer than four fields must be an error")
	}
	if got, err := parseAllocation(""); err != nil || len(got) != 0 {
		t.Fatalf("empty annotation: %v, %v", got, err)
	}
}

func TestParseCUMaskAndOverlap(t *testing.T) {
	a, err := parseCUMask("0:0-75")
	if err != nil {
		t.Fatal(err)
	}
	b, err := parseCUMask("0:76-151")
	if err != nil {
		t.Fatal(err)
	}
	if len(a[0]) != 76 || len(b[0]) != 76 {
		t.Fatalf("unexpected CU counts: %d, %d", len(a[0]), len(b[0]))
	}
	if overlap := cuMaskOverlap(a[0], b[0]); overlap != 0 {
		t.Fatalf("expected disjoint masks, got %d overlapping CUs", overlap)
	}

	multi, err := parseCUMask("0:0-3,8;1:10-12")
	if err != nil {
		t.Fatal(err)
	}
	if len(multi[0]) != 5 || len(multi[1]) != 3 {
		t.Fatalf("unexpected multi-GPU CU counts: %v", multi)
	}
	if overlap := cuMaskOverlap(a[0], multi[0]); overlap != 5 {
		t.Fatalf("expected 5 overlapping CUs, got %d", overlap)
	}

	for _, bad := range []string{"", "0", "0:", "0:5-2", "x:0-1"} {
		if _, err := parseCUMask(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestParseHipProbe(t *testing.T) {
	raw := "MEM_INFO rc=0 free=2147483648 total=2147483648\nALLOC_UNDER rc=0 bytes=1073741824\nALLOC_OVER rc=2 bytes=2684354560\n"
	got, err := parseHipProbe(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalBytes != 2147483648 || got.UnderRC != 0 || got.OverRC != 2 || !got.HasOver {
		t.Fatalf("unexpected probe parse: %+v", got)
	}
	if _, err := parseHipProbe("garbage"); err == nil {
		t.Fatal("expected error for incomplete probe output")
	}
}
