package acctbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"math/big"
	"math/rand"
	"regexp"
	"sort"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func validSize(cpu, memGB, diskGB int64) bool {
	return cpu >= 1 && cpu <= 64 && memGB >= 1 && memGB <= 256 && diskGB >= 1 && diskGB <= 1000
}

func checkedAmount(quantityMicros, rateMicros int64) (int64, bool) {
	num := new(big.Int).Mul(big.NewInt(quantityMicros), big.NewInt(rateMicros))
	quo, rem := new(big.Int).QuoRem(num, big.NewInt(1000000), new(big.Int))
	absRem := new(big.Int).Abs(rem)
	if absRem.Cmp(big.NewInt(500000)) >= 0 {
		if num.Sign() < 0 {
			quo.Sub(quo, big.NewInt(1))
		} else {
			quo.Add(quo, big.NewInt(1))
		}
	}
	if !quo.IsInt64() {
		return 0, false
	}
	return quo.Int64(), true
}

func checkedMinutesCost(cpu, memGB, diskGB int64, windows int64, rate *appauth.Rate) (int64, bool) {
	cq, mq, dq := appauth.WindowQuantities(cpu, memGB, diskGB, 60, true)
	total := int64(0)
	for _, pair := range [][2]int64{{cq, rate.CPUKSecMicros}, {mq, rate.MemGBKSecMicros}, {dq, rate.DiskGBKMinMicros}} {
		amount, ok := checkedAmount(pair[0], pair[1])
		if !ok {
			return 0, false
		}
		for i := int64(0); i < windows; i++ {
			sum := total + amount
			if (amount > 0 && sum < total) || (amount < 0 && sum > total) {
				return 0, false
			}
			total = sum
		}
	}
	return total, true
}

func checkedPrecheckCost(cpu, memGB, diskGB int64, rate *appauth.Rate) (int64, bool) {
	return checkedMinutesCost(cpu, memGB, diskGB, 10, rate)
}

func hourlyScore(cpu, memGB, diskGB int64, rate appauth.Rate) int64 {
	total, ok := checkedMinutesCost(cpu, memGB, diskGB, 60, &rate)
	if !ok {
		return math.MaxInt64
	}
	return total
}

type sizeRequest struct {
	CPU    int64 `json:"cpu"`
	MemGB  int64 `json:"mem_gb"`
	DiskGB int64 `json:"disk_gb"`
}

type createRequest struct {
	Snapshot        string        `json:"snapshot"`
	Size            *sizeRequest  `json:"size"`
	Sealed          bool          `json:"sealed"`
	SealedOnly      *bool         `json:"sealed_only"`
	Regions         []string      `json:"regions"`
	ProviderAppID   string        `json:"provider_app_id"`
	Providers       []string      `json:"providers"`
	MaxRate         *appauth.Rate `json:"max_rate"`
	MaxHourlyMicros int64         `json:"max_hourly_micros"`
	ImageHash       string        `json:"image_hash"`

	maxRateNames map[string]bool
}

var imageHashShape = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var rateFieldNames = map[string]bool{"cpu_ksec_micros": true, "mem_gb_ksec_micros": true, "disk_gb_kmin_micros": true}

func refusedCreateLimit(body []byte) (string, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", false
	}
	if raw, ok := fields["provider_app_id"]; ok {
		var id string
		if json.Unmarshal(raw, &id) != nil || id == "" {
			return "provider_app_id", true
		}
	}
	if raw, ok := fields["size"]; ok {
		var size sizeRequest
		if json.Unmarshal(raw, &size) != nil || size.CPU <= 0 || size.MemGB <= 0 || size.DiskGB <= 0 {
			return "size", true
		}
	}
	if raw, ok := fields["image_hash"]; ok {
		var imageHash string
		if json.Unmarshal(raw, &imageHash) != nil || !imageHashShape.MatchString(imageHash) {
			return "image_hash", true
		}
	}
	if raw, ok := fields["sealed_only"]; ok {
		var sealedOnly bool
		if json.Unmarshal(raw, &sealedOnly) != nil {
			return "sealed_only", true
		}
	}
	if raw, ok := fields["regions"]; ok {
		var regions []string
		if json.Unmarshal(raw, &regions) != nil || len(regions) == 0 {
			return "regions", true
		}
		for _, name := range regions {
			if !appauth.KnownRegion(name) {
				return "regions", true
			}
		}
	}
	if raw, ok := fields["providers"]; ok {
		var ps []string
		if json.Unmarshal(raw, &ps) != nil || len(ps) == 0 {
			return "providers", true
		}
	}
	if raw, ok := fields["max_hourly_micros"]; ok {
		if !wholePositiveJSON(raw) {
			return "max_hourly_micros", true
		}
	}
	if raw, ok := fields["max_rate"]; ok {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil || len(m) == 0 {
			return "max_rate", true
		}
		for name, v := range m {
			if !rateFieldNames[name] {
				return name, true
			}
			if !wholeNonNegativeJSON(v) {
				return name, true
			}
		}
	}
	return "", false
}

func wholePositiveJSON(raw []byte) bool {
	if !rawIsNumber(raw) {
		return false
	}
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return false
	}
	f, err := n.Float64()
	if err != nil {
		return false
	}
	if f != float64(int64(f)) {
		return false
	}
	if f > 1<<62 {
		return false
	}
	return f > 0
}

func wholeNonNegativeJSON(raw []byte) bool {
	if !rawIsNumber(raw) {
		return false
	}
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return false
	}
	f, err := n.Float64()
	if err != nil {
		return false
	}
	if f != float64(int64(f)) {
		return false
	}
	if f > 1<<62 {
		return false
	}
	return f >= 0
}

func rawIsNumber(raw []byte) bool {
	s := string(bytes.TrimSpace(raw))
	if s == "" {
		return false
	}
	return s[0] == '-' || s[0] >= '0' && s[0] <= '9'
}

type candidate struct {
	Listing
	CPU          int64
	MemGB        int64
	DiskGB       int64
	SnapshotName string
	ImageHash    string
}

func (c *candidate) matchesSize() bool {
	return validSize(c.CPU, c.MemGB, c.DiskGB)
}

type exclusionCounts struct {
	NotListed  int64 `json:"not_listed"`
	Sealed     int64 `json:"sealed"`
	SealedOnly int64 `json:"sealed_only"`
	Regions    int64 `json:"regions"`
	Providers  int64 `json:"providers"`
	MaxRate    int64 `json:"max_rate"`
	Snapshot   int64 `json:"snapshot"`
	MaxHourly  int64 `json:"max_hourly"`
}

func (b *Broker) candidates(ctx context.Context, r createRequest, snaps map[string]map[string]SnapshotSize) ([]candidate, exclusionCounts) {
	listings, err := b.Store.ListBriefListings(ctx)
	counts := exclusionCounts{}
	if err != nil {
		return nil, counts
	}
	provSet := map[string]bool{}
	for _, p := range r.Providers {
		provSet[p] = true
	}
	regionSet := map[string]bool{}
	for _, name := range r.Regions {
		regionSet[name] = true
	}
	var out []candidate
	for _, l := range listings {
		if l.State != ListingListed {
			counts.NotListed++
			continue
		}
		if l.SealedOnly && !r.Sealed {
			counts.Sealed++
			continue
		}
		if r.SealedOnly != nil && *r.SealedOnly && !l.SealedOnly {
			counts.SealedOnly++
			continue
		}
		if len(regionSet) > 0 && !regionSet[l.Region] {
			counts.Regions++
			continue
		}
		if len(provSet) > 0 && !provSet[l.AppID] {
			counts.Providers++
			continue
		}
		if r.ProviderAppID != "" && l.AppID != r.ProviderAppID {
			counts.Providers++
			continue
		}
		if r.MaxRate != nil {
			over := false
			for name, listed := range r.maxRateNames {
				if !listed {
					continue
				}
				switch name {
				case "cpu_ksec_micros":
					over = over || l.Rate.CPUKSecMicros > r.MaxRate.CPUKSecMicros
				case "mem_gb_ksec_micros":
					over = over || l.Rate.MemGBKSecMicros > r.MaxRate.MemGBKSecMicros
				case "disk_gb_kmin_micros":
					over = over || l.Rate.DiskGBKMinMicros > r.MaxRate.DiskGBKMinMicros
				}
			}
			if over {
				counts.MaxRate++
				continue
			}
		}
		sz, ok := chooseSnapshot(snaps[l.AppID], r, l.Rate)
		if !ok {
			counts.Snapshot++
			continue
		}
		cand := candidate{Listing: l, CPU: sz.CPU, MemGB: sz.MemGB, DiskGB: sz.DiskGB,
			SnapshotName: sz.Name, ImageHash: sz.ImageHash}
		if !cand.matchesSize() {
			counts.Snapshot++
			continue
		}
		if r.MaxHourlyMicros > 0 && appauth.HourlyCost(sz.CPU, sz.MemGB, sz.DiskGB, &l.Rate) > r.MaxHourlyMicros {
			counts.MaxHourly++
			continue
		}
		out = append(out, cand)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return hourlyScore(out[i].CPU, out[i].MemGB, out[i].DiskGB, out[i].Rate) <
			hourlyScore(out[j].CPU, out[j].MemGB, out[j].DiskGB, out[j].Rate)
	})
	for i := 1; i < len(out); i++ {
		if hourlyScore(out[i-1].CPU, out[i-1].MemGB, out[i-1].DiskGB, out[i-1].Rate) ==
			hourlyScore(out[i].CPU, out[i].MemGB, out[i].DiskGB, out[i].Rate) {
			if rand.Intn(2) == 0 {
				out[i-1], out[i] = out[i], out[i-1]
			}
		}
	}
	last := b.providersTriedLast()
	sort.SliceStable(out, func(i, j int) bool { return !last[out[i].AppID] && last[out[j].AppID] })
	return out, counts
}

const triedLastSpan = 10 * time.Minute

func chooseSnapshot(snaps map[string]SnapshotSize, r createRequest, rate appauth.Rate) (SnapshotSize, bool) {
	names := make([]string, 0, len(snaps))
	for name := range snaps {
		names = append(names, name)
	}
	sort.Strings(names)
	var best *SnapshotSize
	bestCost := int64(0)
	for _, name := range names {
		sn := snaps[name]
		if r.Snapshot != "" && name != r.Snapshot {
			continue
		}
		if r.ImageHash != "" && sn.ImageHash != r.ImageHash {
			continue
		}
		if !validSize(sn.CPU, sn.MemGB, sn.DiskGB) {
			continue
		}
		if r.Size != nil && (sn.CPU != r.Size.CPU || sn.MemGB != r.Size.MemGB || sn.DiskGB != r.Size.DiskGB) {
			continue
		}
		cost := appauth.HourlyCost(sn.CPU, sn.MemGB, sn.DiskGB, &rate)
		if best != nil && cost >= bestCost {
			continue
		}
		copy := sn
		best = &copy
		bestCost = cost
	}
	if best == nil {
		return SnapshotSize{}, false
	}
	return *best, true
}

func (b *Broker) tryLast(appID string) {
	b.unansweredMu.Lock()
	defer b.unansweredMu.Unlock()
	if b.unanswered == nil {
		b.unanswered = map[string]time.Time{}
	}
	b.unanswered[appID] = b.Now()
}

func (b *Broker) tryAsUsual(appID string) {
	b.unansweredMu.Lock()
	defer b.unansweredMu.Unlock()
	delete(b.unanswered, appID)
}

func (b *Broker) providersTriedLast() map[string]bool {
	b.unansweredMu.Lock()
	defer b.unansweredMu.Unlock()
	last := map[string]bool{}
	for appID, at := range b.unanswered {
		if b.Now().Sub(at) < triedLastSpan {
			last[appID] = true
		} else {
			delete(b.unanswered, appID)
		}
	}
	return last
}
