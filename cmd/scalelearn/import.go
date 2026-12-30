package main

import (
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale/learn"
)

// importBurstGPT makes the stored file from the published one.
func importBurstGPT(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }() // only read from
	convs, err := learn.ReadBurstGPT(in, learn.BurstGPTKept)
	if err != nil {
		return err
	}
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if err := learn.Write(out, convs); err != nil {
		return err
	}
	requests := 0
	for _, c := range convs {
		requests += len(c.Turns)
	}
	fmt.Printf("%d conversations and %d requests written to %s\n", len(convs), requests, to)
	return out.Close()
}

// describeMooncake puts Mooncake's requests back into conversations and
// says what came out. The trace is an hour long, which is too short to try
// an autoscaler on whose shortest wait is eight minutes, so it is not one
// of the loads. This is here so that what docs/autoscaling-ml.md says of
// it can be checked.
func describeMooncake(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }() // only read from
	convs, err := learn.ReadMooncake(in)
	if err != nil {
		return err
	}
	requests, longer, inLonger := 0, 0, 0
	var last time.Duration
	var gaps []float64
	for _, c := range convs {
		requests += len(c.Turns)
		if len(c.Turns) > 1 {
			longer++
			inLonger += len(c.Turns)
		}
		for i, t := range c.Turns {
			last = max(last, t.At)
			if i > 0 {
				gaps = append(gaps, (t.At - c.Turns[i-1].At).Seconds())
			}
		}
	}
	slices.Sort(gaps)
	fmt.Printf("%d requests over %v\n", requests, last.Round(time.Minute))
	fmt.Printf("%d conversations, of which %d have more than one request and hold %d of the requests\n", len(convs), longer, inLonger)
	if len(gaps) > 0 {
		at := func(share float64) float64 { return gaps[int(share*float64(len(gaps)-1))] }
		fmt.Printf("time between two requests of one conversation: half under %.0f s, nine in ten under %.0f s, the longest %.0f s\n", at(0.5), at(0.9), at(1))
	}
	return nil
}
