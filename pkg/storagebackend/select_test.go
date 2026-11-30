package storagebackend

import (
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestSelect(t *testing.T) {
	cases := []struct {
		env     map[string]string
		want    string
		wantErr string
	}{
		{map[string]string{}, AdapterNone, ""},
		{map[string]string{EnvAdapter: " NONE "}, AdapterNone, ""},
		{map[string]string{EnvAdapter: "mantafs", EnvMantaFSEndpoint: "m:1"}, AdapterMantaFS, ""},
		{map[string]string{EnvAdapter: "flexa"}, AdapterFlexA, ""},
		{map[string]string{EnvAdapter: "stub", EnvStubFixture: "testdata/stub-fixture.json"}, AdapterStub, ""},
		{map[string]string{EnvAdapter: "stub"}, "", EnvStubFixture},
		{map[string]string{EnvAdapter: "gluesys"}, "", "unknown"},
	}
	for _, c := range cases {
		a, err := Select(envOf(c.env))
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("env %v: want error containing %q, got %v", c.env, c.wantErr, err)
			}
			continue
		}
		if err != nil || a.Name() != c.want {
			t.Fatalf("env %v: want %s, got %v err=%v", c.env, c.want, a, err)
		}
	}
}

func TestRouterMapsCSIDriverAndStorageClass(t *testing.T) {
	r, err := RouterFromEnv(envOf(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	if got, basis := r.AdapterFor(Volume{CSIDriver: "csi.flexa.com", StorageClass: "flexa-sc-lustre"}); got != AdapterFlexA || !strings.Contains(basis, "csi-driver") {
		t.Fatalf("csi.flexa.com must route to flexa, got %q (%s)", got, basis)
	}
	if got, _ := r.AdapterFor(Volume{CSIDriver: "nfs.csi.k8s.io", StorageClass: "nfs-client"}); got != "" {
		t.Fatalf("platform volume must not route to a backend adapter, got %q", got)
	}
	r, err = RouterFromEnv(envOf(map[string]string{EnvSCAdapters: "partner-sc=mantafs", EnvCSIAdapters: "csi.flexa.com=flexa,csi.other=stub"}))
	if err != nil {
		t.Fatal(err)
	}
	if got, basis := r.AdapterFor(Volume{CSIDriver: "csi.flexa.com", StorageClass: "partner-sc"}); got != AdapterMantaFS || !strings.Contains(basis, "storage-class") {
		t.Fatalf("storage class route takes precedence, got %q (%s)", got, basis)
	}
	for _, bad := range []map[string]string{{EnvSCAdapters: "x=bogus"}, {EnvCSIAdapters: "novalue"}, {EnvSCAdapters: "=flexa"}} {
		if _, err := RouterFromEnv(envOf(bad)); err == nil {
			t.Fatalf("malformed route %v must fail", bad)
		}
	}
}

func TestForVolumeRoutedToOtherAdapterIsNotConnected(t *testing.T) {
	r, _ := RouterFromEnv(envOf(map[string]string{}))
	stub := newFixtureStub(t)
	flexVol := Volume{Namespace: "fixture-ns", PVC: "fixture-hot", CSIDriver: "csi.flexa.com"}
	a := ForVolume(stub, r, flexVol)
	if a.Name() != AdapterFlexA || a.Capabilities().Connected {
		t.Fatalf("FlexA volume must be answered by the (not connected) flexa adapter, got %s", a.Name())
	}
	if ForVolume(stub, r, hot).Name() != AdapterStub {
		t.Fatal("unrouted volume uses the selected adapter")
	}
	if ForVolume(NewFlexA(), r, flexVol).Name() != AdapterFlexA {
		t.Fatal("selected adapter matching the route is used as is")
	}
}
