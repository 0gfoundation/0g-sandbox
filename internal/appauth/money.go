package appauth

import "math/big"

type Rate struct {
	CPUKSecMicros    int64 `json:"cpu_ksec_micros"`
	MemGBKSecMicros  int64 `json:"mem_gb_ksec_micros"`
	DiskGBKMinMicros int64 `json:"disk_gb_kmin_micros"`
}

func Amount(quantityMicros, rateMicros int64) int64 {
	q := big.NewInt(quantityMicros)
	r := big.NewInt(rateMicros)
	num := new(big.Int).Mul(q, r)
	den := big.NewInt(1000000)
	quo, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	absRem := new(big.Int).Abs(rem)
	half := big.NewInt(500000)
	if absRem.Cmp(half) >= 0 {
		if num.Sign() < 0 {
			quo.Sub(quo, big.NewInt(1))
		} else {
			quo.Add(quo, big.NewInt(1))
		}
	}
	return quo.Int64()
}

func WindowQuantities(cpu, memGB, diskGB, runSecs int64, present bool) (cpuQty, memQty, diskQty int64) {
	if !present {
		return 0, 0, 0
	}
	cpuQty = cpu * runSecs * 1000
	memQty = memGB * runSecs * 1000
	diskQty = diskGB * 1000 * 1000
	if runSecs == 0 {
		cpuQty = 0
		memQty = 0
	}
	return cpuQty, memQty, diskQty
}

func PrecheckCost(cpu, memGB, diskGB int64, rate *Rate) int64 {
	cq, mq, dq := WindowQuantities(cpu, memGB, diskGB, 600, true)
	return Amount(cq, rate.CPUKSecMicros) + Amount(mq, rate.MemGBKSecMicros) + Amount(dq, rate.DiskGBKMinMicros)
}

func HourlyCost(cpu, memGB, diskGB int64, rate *Rate) int64 {
	cq, mq, dq := WindowQuantities(cpu, memGB, diskGB, 3600, true)
	return Amount(cq, rate.CPUKSecMicros) + Amount(mq, rate.MemGBKSecMicros) + Amount(dq, rate.DiskGBKMinMicros)
}
