package commandmode

import "testing"

func TestAProgramParksOnWhatItAsksTheHost(t *testing.T) {
	for program, want := range map[string]bool{
		`wait "$db/records.db" "SELECT id FROM tasks WHERE state = 'done'"`:    true,
		`wait "SELECT id FROM tasks WHERE id = '$id'"`:                         true,
		`wait --new --param "'$id'" "$db/records.db" "SELECT seq FROM output"`: true,
		`wait watch#1`: true,
		`make; timeout 10m wait "$db/app.db" "$query AND 1"`: true,
		`if true; then (wait "$db/app.db" "SELECT 1"); fi`:   true,
		`out=$(wait w_12)`: true,
		`wait "$db/records.db" "SELECT 1" & echo started`: true,
		`wait --preview "$db/records.db" "SELECT 1"`:      false,
		`wait`:            false,
		`make & wait $!`:  false,
		`a & b & wait -n`: false,
		`wait %1 42 0b9a1f5e-5a0b-4f0e-9a53-2f2f0c1f7d11`: false,
		`sleep 30`:                                false,
		`subscribe "$db/records.db" "SELECT 1"`:   false,
		`echo 'wait "$db/records.db" "SELECT 1"'`: false,
		`wait "$db/records.db" "SELECT`:           false,
	} {
		if got := ParksOnHostCondition(t.Context(), program); got != want {
			t.Errorf("%s: parks = %t, want %t", program, got, want)
		}
	}
}
