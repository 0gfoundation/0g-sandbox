package main

import (
	"strings"
	"testing"
)

func TestParseHourlyMicrosIsExact(t *testing.T) {
	for input, want := range map[string]int64{
		"0.1":      100000,
		"1":        1000000,
		"0.000001": 1,
		"12.34":    12340000,
		"1.5":      1500000,
	} {
		got, err := parseHourlyMicros(input)
		if err != nil {
			t.Fatalf("parseHourlyMicros(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("parseHourlyMicros(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestParseHourlyMicrosRefusesWhatTheBrokerRefuses(t *testing.T) {
	for _, input := range []string{"", "abc", "0", "0.0", "-0.1", "0.0000001", "1.0000001"} {
		if got, err := parseHourlyMicros(input); err == nil {
			t.Fatalf("parseHourlyMicros(%q) = %d, want an error", input, got)
		}
	}
}

func TestParseSizeSpecForCreate(t *testing.T) {
	cpu, mem, disk, err := parseSizeSpec("2,4,10")
	if err != nil || cpu != 2 || mem != 4 || disk != 10 {
		t.Fatalf("parseSizeSpec(\"2,4,10\") = %d,%d,%d,%v", cpu, mem, disk, err)
	}
	for _, bad := range []string{"", "2,4", "a,b,c", "2,4,10,1", "0,4,10", "2,-4,10", " 2 , 4 , 10 "} {
		if _, _, _, err := parseSizeSpec(bad); err == nil {
			t.Fatalf("parseSizeSpec(%q) was accepted", bad)
		}
	}
}

func TestMicrosToDollarsPrintsFourDecimals(t *testing.T) {
	for micros, want := range map[int64]string{
		82900:   "0.0829",
		37800:   "0.0378",
		100000:  "0.1000",
		1000000: "1.0000",
		0:       "0.0000",
		1:       "0.0000",
		82956:   "0.0830",
		82950:   "0.0830",
	} {
		if got := microsToDollars(micros); got != want {
			t.Fatalf("microsToDollars(%d) = %q, want %q", micros, got, want)
		}
	}
}

func TestCreateSummaryNamesTheProviderAndThePrice(t *testing.T) {
	summary, ok := createSummary([]byte(`{"id":"sbx-e2e","provider_app_id":"prov-1","hourly_micros":37800}`))
	if !ok {
		t.Fatal("a broker answer with provider_app_id and hourly_micros got no summary line")
	}
	if summary != "Provider prov-1, $0.0378 per hour" {
		t.Fatalf("summary = %q", summary)
	}
	if summary, ok := createSummary([]byte(`{"id":"sbx-e2e"}`)); ok {
		t.Fatalf("an answer without the broker fields printed %q", summary)
	}
	if _, ok := createSummary([]byte(`not json`)); ok {
		t.Fatal("a non-JSON answer got a summary line")
	}
	if summary, ok := createSummary([]byte(`{"id":"sbx-e2e","provider_app_id":"prov-1"}`)); ok {
		t.Fatalf("an answer without hourly_micros printed %q", summary)
	}
}

func TestCreateSummaryTrimsNothingFromTheProvider(t *testing.T) {
	summary, ok := createSummary([]byte(`{"provider_app_id":"app 2","hourly_micros":82900}`))
	if !ok || !strings.Contains(summary, "Provider app 2, $0.0829 per hour") {
		t.Fatalf("summary = %q, %v", summary, ok)
	}
}
