package main

import (
	"encoding/json"
	"fmt"
	"sort"
)

type listingsSnapshot struct {
	Name         string `json:"name"`
	CPU          int64  `json:"cpu"`
	MemGB        int64  `json:"mem_gb"`
	DiskGB       int64  `json:"disk_gb"`
	HourlyMicros int64  `json:"hourly_micros"`
}

type listingsEntry struct {
	AppID       string             `json:"app_id"`
	State       string             `json:"state"`
	SealedOnly  bool               `json:"sealed_only"`
	RefreshNote string             `json:"refresh_note"`
	Snapshots   []listingsSnapshot `json:"snapshots"`
}

type listingRow struct {
	line         string
	appID        string
	snapshot     string
	hourlyMicros int64
	suspended    bool
}

func listingsLines(body []byte) ([]string, error) {
	var answer struct {
		Listings []listingsEntry `json:"listings"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, err
	}
	var rows []listingRow
	for _, l := range answer.Listings {
		switch l.State {
		case "suspended":
			if l.RefreshNote != "" {
				rows = append(rows, listingRow{suspended: true, appID: l.AppID, line: fmt.Sprintf("%s  suspended: %s", l.AppID, l.RefreshNote)})
			} else {
				rows = append(rows, listingRow{suspended: true, appID: l.AppID, line: fmt.Sprintf("%s  suspended", l.AppID)})
			}
		case "listed":
			for _, sn := range l.Snapshots {
				line := fmt.Sprintf("%s  %s  %d cpu  %d GB mem  %d GB disk  $%s per hour",
					l.AppID, sn.Name, sn.CPU, sn.MemGB, sn.DiskGB, microsToDollars(sn.HourlyMicros))
				if l.SealedOnly {
					line += "  sealed only"
				}
				rows = append(rows, listingRow{appID: l.AppID, snapshot: sn.Name, hourlyMicros: sn.HourlyMicros, line: line})
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].suspended != rows[j].suspended {
			return rows[i].suspended == false
		}
		if rows[i].suspended {
			return rows[i].appID < rows[j].appID
		}
		if rows[i].hourlyMicros != rows[j].hourlyMicros {
			return rows[i].hourlyMicros < rows[j].hourlyMicros
		}
		if rows[i].appID != rows[j].appID {
			return rows[i].appID < rows[j].appID
		}
		return rows[i].snapshot < rows[j].snapshot
	})
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.line
	}
	return out, nil
}
