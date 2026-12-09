package compliance

import "testing"

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		label   string
		value   string
		set     bool
		enabled bool
		invalid bool
	}{
		{label: "unset", enabled: true},
		{label: "true", value: "true", set: true, enabled: true},
		{label: "on", value: "on", set: true, enabled: true},
		{label: "false", value: "false", set: true},
		{label: "off", value: "off", set: true},
		{label: "invalid", value: "typo", set: true, invalid: true},
		{label: "empty", set: true, invalid: true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			if enabled, err := mode(tc.value, tc.set); (err != nil) != tc.invalid || enabled != tc.enabled {
				t.Fatalf("mode: enabled=%t err=%v, want enabled=%t error=%t", enabled, err, tc.enabled, tc.invalid)
			}
			for _, uid := range []int{501, 0} {
				enabled, err := check(tc.value, tc.set, uid)
				wantErr := tc.invalid || (uid == 0 && tc.enabled)
				if (err != nil) != wantErr || (!wantErr && enabled != tc.enabled) {
					t.Fatalf("UID %d: enabled=%t err=%v, want enabled=%t error=%t", uid, enabled, err, tc.enabled, wantErr)
				}
			}
		})
	}
}
