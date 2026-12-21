package acctbroker

import (
	"context"
	"math/rand"
	"sort"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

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

func hourlyScore(r createRequest, rate appauth.Rate) int64 {
	return 360*(r.CPU*rate.CPUKSecMicros+r.MemGB*rate.MemGBKSecMicros) + 6*r.DiskGB*rate.DiskGBKMinMicros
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
