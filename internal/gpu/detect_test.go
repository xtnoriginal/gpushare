package gpu

import "testing"

func TestParseGPUs(t *testing.T) {
	out := "NVIDIA GeForce RTX 3090, 24576, 550.54.14, GPU-1111\nNVIDIA GeForce RTX 3060, 12288, 550.54.14, GPU-2222\n"
	g, err := parseGPUs(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 2 || g[0].MemoryMB != 24576 || g[1].Name != "NVIDIA GeForce RTX 3060" {
		t.Fatalf("parsed wrong: %+v", g)
	}
	if _, err := parseGPUs(""); err == nil {
		t.Fatal("empty output should be an error")
	}
}
