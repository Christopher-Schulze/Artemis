package observe

import "testing"

func TestRingCountsSurviveClearingAndCountEveryOverwrite(t *testing.T) {
	config := DefaultLiveConfig()
	config.ConsoleCapacity, config.NetworkCapacity = 3, 2
	collector, err := NewLiveCollector(liveCaller{}, nil, config)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		collector.RecordConsole(ConsoleEntry{Level: ConsoleLevelInfo, Args: []string{"ready"}})
		collector.RecordNetwork(NetworkEvent{RequestID: "r", URL: "https://fixture.test"})
	}
	console, network := collector.RingCounts()
	if console != (RingCounts{Frames: 5, Dropped: 2, Entries: 3, Capacity: 3}) || network != (RingCounts{Frames: 5, Dropped: 3, Entries: 2, Capacity: 2}) {
		t.Fatalf("counts = %+v and %+v", console, network)
	}
	if err := collector.Close(); err != nil {
		t.Fatal(err)
	}
	console, network = collector.RingCounts()
	if console != (RingCounts{Frames: 5, Dropped: 2, Capacity: 3}) || network != (RingCounts{Frames: 5, Dropped: 3, Capacity: 2}) {
		t.Fatalf("counts after closing = %+v and %+v", console, network)
	}
}
