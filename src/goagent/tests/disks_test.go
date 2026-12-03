package main

import (
	"strings"
	"testing"
)

func TestParseDisksKeepsVolumesAndDropsSystemNoise(t *testing.T) {
	out := "" +
		"Filesystem 1024-blocks Used Available Capacity Mounted on\n" +
		"/dev/disk3s1s1 100 20 80 20% /\n" +
		"devfs 1 1 0 100% /dev\n" +
		"/dev/disk3s6 10 1 9 10% /System/Volumes/VM\n" +
		"/dev/disk3s5 500 100 400 20% /System/Volumes/Data\n" +
		"map auto_home 0 0 0 100% /System/Volumes/Data/home\n" +
		"/dev/disk10 1000 100 900 10% /Volumes/RENDER\n" +
		"/dev/disk5 100 50 50 50% /Volumes/My Home\n" +
		"/dev/disk12 10 9 1 90% /Library/Developer/CoreSimulator/Volumes/iOS\n"
	rows := parseDisks(out)
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, row.name+" "+row.path)
	}
	want := []string{
		"система /",
		"Data /System/Volumes/Data",
		"My Home /Volumes/My Home",
		"RENDER /Volumes/RENDER",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%v", got)
	}
	if rows[0].free != 80*1024 || rows[3].free != 900*1024 {
		t.Fatalf("free %#v", rows)
	}
}

func TestBuildDiskListUsesStub(t *testing.T) {
	prev := dfAllRunner
	dfAllRunner = func() (string, error) {
		return "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/disk4 100 0 10 90% /Volumes/RENDER\n", nil
	}
	t.Cleanup(func() { dfAllRunner = prev })
	text, err := buildDiskList()
	if err != nil || text != "RENDER  /Volumes/RENDER  10 КБ свободно" {
		t.Fatalf("%v %q", err, text)
	}
}
