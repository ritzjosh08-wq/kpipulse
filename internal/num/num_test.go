package num

import (
	"encoding/json"
	"math"
	"testing"
)

func TestFloatJSON(t *testing.T) {
	b, err := json.Marshal([]Float{1.5, NaN(), Float(math.Inf(1)), 0})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != "[1.5,null,null,0]" {
		t.Fatalf("marshal = %s", got)
	}
	var back []Float
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back[0] != 1.5 || back[1].Valid() || back[3] != 0 {
		t.Fatalf("unmarshal = %v", back)
	}
}
