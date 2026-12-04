package tfb

import "testing"

func TestNewRandomNumbersChangeEveryRowUniquely(t *testing.T) {
	for range 50 {
		ws := make([]World, 500)
		for i := range ws {
			ws[i] = World{ID: int32(i + 1), RandomNumber: RandomID()}
		}
		old := make([]int32, len(ws))
		for i, w := range ws {
			old[i] = w.RandomNumber
		}
		NewRandomNumbers(ws)
		seen := map[int32]bool{}
		for i, w := range ws {
			if w.RandomNumber < 1 || w.RandomNumber > WorldRows || w.RandomNumber == old[i] || seen[w.RandomNumber] {
				t.Fatalf("row %d: old %d new %d (seen %v)", i, old[i], w.RandomNumber, seen[w.RandomNumber])
			}
			seen[w.RandomNumber] = true
		}
	}
}
