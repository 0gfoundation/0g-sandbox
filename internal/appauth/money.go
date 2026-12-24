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
	cpuQty = cpu * runSecs * 1000
	memQty = memGB * runSecs * 1000
	if present {
		diskQty = diskGB * 1000
	}
	return cpuQty, memQty, diskQty
}

func minutesCost(cpu, memGB, diskGB int64, windows int64, rate *Rate) int64 {
	total := int64(0)
	for i := int64(0); i < windows; i++ {
		cq, mq, dq := WindowQuantities(cpu, memGB, diskGB, 60, true)
		total += Amount(cq, rate.CPUKSecMicros) + Amount(mq, rate.MemGBKSecMicros) + Amount(dq, rate.DiskGBKMinMicros)
	}
	return total
}

func PrecheckCost(cpu, memGB, diskGB int64, rate *Rate) int64 {
	return minutesCost(cpu, memGB, diskGB, 10, rate)
}

func HourlyCost(cpu, memGB, diskGB int64, rate *Rate) int64 {
	return minutesCost(cpu, memGB, diskGB, 60, rate)
}

func StoppedHourlyCost(cpu, memGB, diskGB int64, rate *Rate) int64 {
	return minutesCost(0, 0, diskGB, 60, rate)
}
