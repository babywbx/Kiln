//go:build extended

package resources

import (
	"reflect"
	"testing"
)

func TestCPUQuotaCalculations(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		value string
		want  int
		ok    bool
	}{
		{value: "100000 100000", want: 1, ok: true},
		{value: "150000 100000", want: 2, ok: true},
		{value: "50000 100000", want: 1, ok: true},
		{value: "max 100000"},
		{value: "broken"},
	} {
		got, ok := parseCPUQuotaV2(test.value)
		if got != test.want || ok != test.ok {
			t.Errorf("parseCPUQuotaV2(%q) = %d, %v; want %d, %v", test.value, got, ok, test.want, test.ok)
		}
	}

	if got, ok := cpuQuota(150000, 100000); !ok || got != 2 {
		t.Fatalf("cpuQuota = %d, %v; want 2, true", got, ok)
	}
	if got, ok := cpuQuotaMilli(350000, 100000); !ok || got != 3500 {
		t.Fatalf("cpuQuotaMilli = %d, %v; want 3500, true", got, ok)
	}
}

func TestCgroupDirectoriesResolution(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		self         string
		mounts       string
		controller   string
		wantDirs     []string
		wantTopology bool
	}{
		{
			name:         "host namespace and ancestors",
			self:         "0::/system.slice/kiln.service\n",
			mounts:       "29 23 0:26 / /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			wantDirs:     []string{"/sys/fs/cgroup/system.slice/kiln.service", "/sys/fs/cgroup/system.slice", "/sys/fs/cgroup"},
			wantTopology: true,
		},
		{
			name:         "namespaced mount root",
			self:         "0::/\n",
			mounts:       "29 23 0:26 / /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			wantDirs:     []string{"/sys/fs/cgroup"},
			wantTopology: true,
		},
		{
			name:         "bind-mounted subtree",
			self:         "0::/kubepods.slice/pod/x\n",
			mounts:       "29 23 0:26 /kubepods.slice /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			wantDirs:     []string{"/sys/fs/cgroup/pod/x", "/sys/fs/cgroup/pod", "/sys/fs/cgroup"},
			wantTopology: true,
		},
		{
			name:         "v1 controller mount",
			self:         "2:cpu,cpuacct:/docker/abc\n",
			mounts:       "31 23 0:28 / /sys/fs/cgroup/cpu rw - cgroup cgroup rw,cpu,cpuacct\n",
			controller:   "cpu",
			wantDirs:     []string{"/sys/fs/cgroup/cpu/docker/abc", "/sys/fs/cgroup/cpu/docker", "/sys/fs/cgroup/cpu"},
			wantTopology: true,
		},
		{
			name:         "mount root not component prefix",
			self:         "0::/sandbox/x\n",
			mounts:       "29 23 0:26 /sand /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			wantTopology: true,
		},
		{
			name:         "cgroup escapes namespace",
			self:         "0::/../../init.scope\n",
			mounts:       "29 23 0:26 / /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			wantTopology: true,
		},
		{
			name:         "wrong v2 hierarchy",
			self:         "1::/sandbox/x\n",
			mounts:       "29 23 0:26 / /sys/fs/cgroup ro - cgroup2 cgroup rw\n",
			wantTopology: false,
		},
		{
			name:         "invalid mount escape",
			self:         "0::/sandbox/x\n",
			mounts:       `29 23 0:26 / /sys/fs/cgroup\04x ro - cgroup2 cgroup rw` + "\n",
			wantTopology: true,
		},
		{
			name:         "known topology without legacy fallback",
			self:         "0::/sandbox/x\n",
			mounts:       "29 23 0:26 /other /nonstandard/cgroup ro - cgroup2 cgroup rw\n",
			wantTopology: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dirs, topologyFound := resolveCgroupDirectories(tc.self, tc.mounts, tc.controller)
			if topologyFound != tc.wantTopology || !reflect.DeepEqual(dirs, tc.wantDirs) {
				t.Fatalf("resolveCgroupDirectories() = %#v, %v; want %#v, %v", dirs, topologyFound, tc.wantDirs, tc.wantTopology)
			}
		})
	}
}

func TestMountAndAncestorPathHelpers(t *testing.T) {
	t.Parallel()

	wantAncestors := []string{"/system.slice/kiln.service", "/system.slice", "/"}
	if got := ancestorDirectories("/system.slice/kiln.service", "/"); !reflect.DeepEqual(got, wantAncestors) {
		t.Fatalf("ancestor directories = %#v, want %#v", got, wantAncestors)
	}
	if got, ok := mountedCgroupPath("/", "/", "/system.slice/kiln.service"); !ok || got != "/system.slice/kiln.service" {
		t.Fatalf("mounted cgroup path = %q, %v; want /system.slice/kiln.service, true", got, ok)
	}
	if got, ok := unescapeMountPath(`/sys/fs/cgroup\777`); ok {
		t.Fatalf("out-of-range escape decoded as %q", got)
	}
	if got, ok := unescapeMountPath(`/sys/fs/cgroup\040slice`); !ok || got != "/sys/fs/cgroup slice" {
		t.Fatalf("valid escape decoded as %q, %v", got, ok)
	}
}

func parseCPUQuotaV2(value string) (int, bool) {
	milli, ok := parseCPUQuotaV2Milli(value)
	if !ok {
		return 0, false
	}
	return roundedUpUnits(milli, 1000), true
}

func cpuQuota(quota, period int64) (int, bool) {
	milli, ok := cpuQuotaMilli(quota, period)
	if !ok {
		return 0, false
	}
	return roundedUpUnits(milli, 1000), true
}
