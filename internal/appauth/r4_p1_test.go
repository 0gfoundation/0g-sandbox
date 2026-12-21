package appauth

import "testing"

func TestR4DiskQuantityIsOneThousandthUnitPerGBMinute(t *testing.T) {
	cpuQty, memQty, diskQty := WindowQuantities(2, 4, 10, 60, true)
	if cpuQty != 2*60*1000 {
		t.Fatalf("cpu quantity = %d, want %d", cpuQty, 2*60*1000)
	}
	if memQty != 4*60*1000 {
		t.Fatalf("mem quantity = %d, want %d", memQty, 4*60*1000)
	}
	if diskQty != 10*1000 {
		t.Fatalf("disk quantity = %d, want %d (one GB-minute = 1/1000 of the unit)", diskQty, 10*1000)
	}
	_, _, diskAbsent := WindowQuantities(2, 4, 10, 60, false)
	if diskAbsent != 0 {
		t.Fatalf("absent window disk quantity = %d, want 0", diskAbsent)
	}
}

func TestR4PrecheckCoversTenMinutesOfDisk(t *testing.T) {
	rate := &Rate{DiskGBKMinMicros: 1000}
	if got := PrecheckCost(0, 0, 10, rate); got != 100 {
		t.Fatalf("10 min of 10 GB at 1000 = %d, want 100", got)
	}
}

func TestR4HourlyCostIsSixtyBilledWindows(t *testing.T) {
	rate := &Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 1000}
	sum := int64(0)
	for i := 0; i < 60; i++ {
		cq, mq, dq := WindowQuantities(2, 4, 10, 60, true)
		sum += Amount(cq, rate.CPUKSecMicros) + Amount(mq, rate.MemGBKSecMicros) + Amount(dq, rate.DiskGBKMinMicros)
	}
	if got := HourlyCost(2, 4, 10, rate); got != sum {
		t.Fatalf("HourlyCost = %d, want the sum of 60 billed windows = %d", got, sum)
	}
}
