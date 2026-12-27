package main

import (
	"io"
	"log"
	"os"
	"testing"
)

// Проверки не ходят к чужим серверам: ни к публичным узлам, ни к STUN.
func TestMain(m *testing.M) {
	beaconNodes, mirrors, judges = nil, nil, nil
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}
