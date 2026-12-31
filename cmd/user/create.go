package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

func parseHourlyMicros(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("must not be empty")
	}
	v, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("must be a decimal number")
	}
	if v.Sign() <= 0 {
		return 0, fmt.Errorf("must be greater than zero")
	}
	scaled := new(big.Rat).Mul(v, new(big.Rat).SetInt64(1000000))
	if scaled.Denom().Cmp(big.NewInt(1)) != 0 {
		return 0, fmt.Errorf("has more than six decimal places")
	}
	if !scaled.Num().IsInt64() {
		return 0, fmt.Errorf("is too large")
	}
	return scaled.Num().Int64(), nil
}

func parseSizeSpec(spec string) (int64, int64, int64, error) {
	parts := strings.Split(spec, ",")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("must be cpu,mem_gb,disk_gb")
	}
	var dims [3]int64
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, 0, fmt.Errorf("must be three positive numbers cpu,mem_gb,disk_gb, got %q", spec)
		}
		dims[i] = n
	}
	return dims[0], dims[1], dims[2], nil
}

func microsToDollars(m int64) string {
	scaled := new(big.Int).Mul(big.NewInt(m), big.NewInt(10000))
	scaled.Add(scaled, big.NewInt(500000))
	scaled.Div(scaled, big.NewInt(1000000))
	whole := new(big.Int).Quo(scaled, big.NewInt(10000))
	frac := new(big.Int).Rem(scaled, big.NewInt(10000))
	return fmt.Sprintf("%s.%04d", whole.String(), frac.Int64())
}

func createSummary(body []byte) (string, bool) {
	var answer struct {
		ProviderAppID string      `json:"provider_app_id"`
		HourlyMicros  json.Number `json:"hourly_micros"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.ProviderAppID == "" || answer.HourlyMicros == "" {
		return "", false
	}
	m, err := answer.HourlyMicros.Int64()
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("Provider %s, $%s per hour", answer.ProviderAppID, microsToDollars(m)), true
}
