package acctbroker

import (
	"context"
	"math"
	"math/big"
	"math/rand"
	"sort"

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

func hourlyScore(r createRequest, rate appauth.Rate) int64 {
	total, ok := checkedMinutesCost(r.CPU, r.MemGB, r.DiskGB, 60, &rate)
	if !ok {
		return math.MaxInt64
	}
	return total
}

type createRequest struct {
	CPU           int64         `json:"cpu"`
	MemGB         int64         `json:"mem_gb"`
	DiskGB        int64         `json:"disk_gb"`
	Image         string        `json:"image"`
	Sealed        bool          `json:"sealed"`
	Registry      string        `json:"registry"`
	ProviderAppID string        `json:"provider_app_id"`
	Providers     []string      `json:"providers"`
	MaxRate       *appauth.Rate `json:"max_rate"`
}

type exclusionCounts struct {
	NotListed int64 `json:"not_listed"`
	Sealed    int64 `json:"sealed"`
	Providers int64 `json:"providers"`
	MaxRate   int64 `json:"max_rate"`
}

func (b *Broker) candidates(ctx context.Context, r createRequest) ([]Listing, exclusionCounts) {
	listings, err := b.Store.ListListings(ctx)
	counts := exclusionCounts{}
	if err != nil {
		return nil, counts
	}
	provSet := map[string]bool{}
	for _, p := range r.Providers {
		provSet[p] = true
	}
	var out []Listing
	for _, l := range listings {
		if l.State != ListingListed {
			counts.NotListed++
			continue
		}
		if l.SealedOnly && !r.Sealed {
			counts.Sealed++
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
		if r.MaxRate != nil &&
			(l.Rate.CPUKSecMicros > r.MaxRate.CPUKSecMicros ||
				l.Rate.MemGBKSecMicros > r.MaxRate.MemGBKSecMicros ||
				l.Rate.DiskGBKMinMicros > r.MaxRate.DiskGBKMinMicros) {
			counts.MaxRate++
			continue
		}
		out = append(out, l)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return hourlyScore(r, out[i].Rate) < hourlyScore(r, out[j].Rate)
	})
	for i := 1; i < len(out); i++ {
		if hourlyScore(r, out[i-1].Rate) == hourlyScore(r, out[i].Rate) {
			if rand.Intn(2) == 0 {
				out[i-1], out[i] = out[i], out[i-1]
			}
		}
	}
	return out, counts
}
