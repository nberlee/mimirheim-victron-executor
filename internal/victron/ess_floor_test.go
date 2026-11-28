package victron

import (
	"context"
	"testing"
)

const (
	acsys0 = "com.victronenergy.acsystem.socketcan_vecan0_sys0"
	acsys1 = "com.victronenergy.acsystem.socketcan_vecan1_sys0"
	multi0 = "com.victronenergy.multi.socketcan_vecan0_vi0_uc755845"
)

// TestReadEssMinimumSoc pins how the ESS floor of the device Dynamic ESS
// drives is resolved, and that every uncertain case is reported as unknown.
func TestReadEssMinimumSoc(t *testing.T) {
	cases := []struct {
		name   string
		seed   func(f *FakeBus)
		want   float64
		wantOK bool
	}{
		{
			name: "selected device floor wins",
			seed: func(f *FakeBus) {
				f.Seed(DefaultSystemService, PathDynamicEssMinimumSoc, Float(30))
				f.Seed(DefaultSystemService, PathActiveSocLimit, Float(60))
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(20))
			},
			want: 30, wantOK: true,
		},
		{
			name: "vebus floor alone",
			seed: func(f *FakeBus) { f.Seed(DefaultSystemService, PathActiveSocLimit, Float(25)) },
			want: 25, wantOK: true,
		},
		{
			name: "multi rs floor, as on the live site",
			seed: func(f *FakeBus) {
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(40))
				f.Seed(multi0, PathEssMinimumSocLimit, Float(10))
			},
			want: 40, wantOK: true,
		},
		{
			name: "agreeing multi rs floors",
			seed: func(f *FakeBus) {
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(40))
				f.Seed(acsys1, PathEssMinimumSocLimit, Float(40))
			},
			want: 40, wantOK: true,
		},
		{
			name: "a second multi rs whose floor is unavailable",
			seed: func(f *FakeBus) {
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(40))
				f.Seed(acsys1, "/Connected", Int(1))
			},
		},
		{
			name: "a second multi rs whose floor is invalid",
			seed: func(f *FakeBus) {
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(40))
				f.Seed(acsys1, PathEssMinimumSocLimit, Float(150))
			},
		},
		{
			name: "a second multi rs without the floor path",
			seed: func(f *FakeBus) {
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(40))
				f.Seed(acsys1, "/Connected", Int(1))
				f.SeedMissing(acsys1, PathEssMinimumSocLimit)
			},
		},
		{
			name: "conflicting multi rs floors",
			seed: func(f *FakeBus) {
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(20))
				f.Seed(acsys1, PathEssMinimumSocLimit, Float(40))
			},
		},
		{
			name: "vebus against multi rs",
			seed: func(f *FakeBus) {
				f.Seed(DefaultSystemService, PathActiveSocLimit, Float(60))
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(20))
			},
		},
		{
			name: "multi services are not dess devices",
			seed: func(f *FakeBus) { f.Seed(multi0, PathEssMinimumSocLimit, Float(40)) },
		},
		{
			name: "nothing published",
			seed: func(f *FakeBus) {},
		},
		{
			name: "out of range is ignored",
			seed: func(f *FakeBus) {
				f.Seed(DefaultSystemService, PathDynamicEssMinimumSoc, Float(-1))
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(40))
			},
			want: 40, wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := NewFakeBus()
			tc.seed(f)
			got, ok, err := NewClient(f, "", "", "").ReadEssMinimumSoc(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Errorf("ReadEssMinimumSoc = %.2f, %v; want %.2f, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestReadEssMinimumSocIgnoresTheSocService: the floor paths are read from
// the system service even when the measured state of charge comes from a
// battery service.
func TestReadEssMinimumSocIgnoresTheSocService(t *testing.T) {
	const battery = "com.victronenergy.battery.socketcan_vecan0"
	f := NewFakeBus()
	f.Seed(DefaultSystemService, PathActiveSocLimit, Float(20))
	f.Seed(acsys0, PathEssMinimumSocLimit, Float(60))
	f.Seed(battery, PathActiveSocLimit, Float(60))
	got, ok, err := NewClient(f, "", battery, "/Soc").ReadEssMinimumSoc(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Errorf("ReadEssMinimumSoc = %.2f, true; want unknown (system 20 against acsystem 60)", got)
	}
}

// TestReadSelfConsumeGridSetpoint pins what a SELFCONSUME window holds the
// grid at: 0 on a Multi RS, which writes that itself, and the ESS grid
// setpoint on VE.Bus, which leaves plain ESS in charge. A system that cannot
// be told apart, or a VE.Bus setpoint that cannot be read, is unknown.
func TestReadSelfConsumeGridSetpoint(t *testing.T) {
	cases := []struct {
		name   string
		seed   func(f *FakeBus)
		want   float64
		wantOK bool
	}{
		{
			name: "multi rs holds zero, whatever the ESS setpoint says",
			seed: func(f *FakeBus) {
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(40))
				f.Seed(DefaultSettingsService, PathEssGridSetpoint, Float(-1000))
			},
			want: 0, wantOK: true,
		},
		{
			name: "vebus holds its ESS setpoint",
			seed: func(f *FakeBus) {
				f.Seed(DefaultSystemService, PathActiveSocLimit, Float(25))
				f.Seed(DefaultSettingsService, PathEssGridSetpoint, Float(-1000))
			},
			want: -1000, wantOK: true,
		},
		{
			name: "vebus setpoint unreadable",
			seed: func(f *FakeBus) {
				f.Seed(DefaultSystemService, PathActiveSocLimit, Float(25))
				f.SeedMissing(DefaultSettingsService, PathEssGridSetpoint)
			},
		},
		{
			name: "vebus and multi rs together",
			seed: func(f *FakeBus) {
				f.Seed(DefaultSystemService, PathActiveSocLimit, Float(25))
				f.Seed(acsys0, PathEssMinimumSocLimit, Float(25))
				f.Seed(DefaultSettingsService, PathEssGridSetpoint, Float(0))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := NewFakeBus()
			tc.seed(f)
			got, ok, err := NewClient(f, "", "", "").ReadSelfConsumeGridSetpoint(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Errorf("got %v, %t; want %v, %t", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
