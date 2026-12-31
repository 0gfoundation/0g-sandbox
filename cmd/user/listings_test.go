package main

import (
	"fmt"
	"strings"
	"testing"
)

func listingsAnswer() []byte {
	return []byte(`{"listings":[
		{"app_id":"prov-2","url":"https://p2","state":"listed",
		 "rate":{"cpu_ksec_micros":500,"mem_gb_ksec_micros":2000,"disk_gb_kmin_micros":3000},
		 "sealed_only":true,"refresh_note":"",
		 "snapshots":[{"name":"s-big","cpu":4,"mem_gb":8,"disk_gb":50,"hourly_micros":66600}]},
		{"app_id":"prov-1","url":"https://p1","state":"listed",
		 "rate":{"cpu_ksec_micros":1000,"mem_gb_ksec_micros":2000,"disk_gb_kmin_micros":3000},
		 "sealed_only":false,"refresh_note":"",
		 "snapshots":[{"name":"s-base","cpu":2,"mem_gb":4,"disk_gb":10,"hourly_micros":37800},
		              {"name":"s-small","cpu":1,"mem_gb":2,"disk_gb":10,"hourly_micros":19800}]},
		{"app_id":"prov-3","url":"https://p3","state":"suspended",
		 "rate":{},"sealed_only":false,"refresh_note":"the registry lookup failed","snapshots":[]}
	]}`)
}

func TestListingsLinesAreCheapestFirst(t *testing.T) {
	lines, err := listingsLines(listingsAnswer())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"prov-1  s-small  1 cpu  2 GB mem  10 GB disk  $0.0198 per hour",
		"prov-1  s-base  2 cpu  4 GB mem  10 GB disk  $0.0378 per hour",
		"prov-2  s-big  4 cpu  8 GB mem  50 GB disk  $0.0666 per hour  sealed only",
		"prov-3  suspended: the registry lookup failed",
	}
	if len(lines) != len(want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line %d = %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestListingsLinesSortTiesAndNotes(t *testing.T) {
	body := []byte(fmt.Sprintf(`{"listings":[
		{"app_id":"b-pr","state":"listed","sealed_only":false,
		 "snapshots":[{"name":"z","cpu":1,"mem_gb":1,"disk_gb":1,"hourly_micros":1000},
		              {"name":"a","cpu":1,"mem_gb":1,"disk_gb":1,"hourly_micros":1000}]},
		{"app_id":"a-pr","state":"listed","sealed_only":false,
		 "snapshots":[{"name":"a","cpu":1,"mem_gb":1,"disk_gb":1,"hourly_micros":1000}]},
		{"app_id":"c-pr","state":"suspended","sealed_only":false,"refresh_note":""}
	]}`))
	lines, err := listingsLines(body)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"a-pr  a  1 cpu  1 GB mem  1 GB disk  $0.0010 per hour",
		"b-pr  a  1 cpu  1 GB mem  1 GB disk  $0.0010 per hour",
		"b-pr  z  1 cpu  1 GB mem  1 GB disk  $0.0010 per hour",
		"c-pr  suspended",
	}
	if len(lines) != len(want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line %d = %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestListingsLinesRefuseWhatIsNotTheAnswer(t *testing.T) {
	if _, err := listingsLines([]byte(`not json`)); err == nil {
		t.Fatal("listingsLines accepted a non-JSON answer")
	}
	if _, err := listingsLines([]byte(`{"listings":"no"}`)); err == nil {
		t.Fatal("listingsLines accepted listings that is not an array")
	}
	lines, err := listingsLines([]byte(`{"listings":[]}`))
	if err != nil || len(lines) != 0 {
		t.Fatalf("an empty answer gave %q, %v", lines, err)
	}
	if _, err := listingsLines(nil); err == nil {
		t.Fatal("listingsLines accepted an empty body")
	}
}

func TestListingsLinesKeepTheFourDecimalsExact(t *testing.T) {
	body := []byte(`{"listings":[{"app_id":"p","state":"listed","sealed_only":false,
		"snapshots":[{"name":"s","cpu":1,"mem_gb":1,"disk_gb":1,"hourly_micros":82950}]}]}`)
	lines, _ := listingsLines(body)
	if !strings.Contains(lines[0], "$0.0830 per hour") {
		t.Fatalf("line = %q, want $0.0830 per hour", lines[0])
	}
}
