// Package reservation holds the warehouse allocation rules.
package reservation

import "sort"

// Line is a requested quantity of one SKU.
type Line struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

// Shortfall describes a line a warehouse cannot cover.
type Shortfall struct {
	SKU       string `json:"sku"`
	Requested int    `json:"requested"`
	Available int    `json:"available"`
}

// Merge sums duplicate SKUs and returns the lines sorted by SKU.
func Merge(lines []Line) []Line {
	sum := map[string]int{}
	for _, l := range lines {
		sum[l.SKU] += l.Quantity
	}
	out := make([]Line, 0, len(sum))
	for sku, q := range sum {
		out = append(out, Line{SKU: sku, Quantity: q})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SKU < out[j].SKU })
	return out
}

// Allocate picks the warehouse that will fulfil the whole reservation.
//
// A reservation is never split: the first warehouse that covers every line
// wins. Warehouses are tried in code order, with preferred (if it exists)
// moved to the front. available maps warehouse code -> SKU -> available units.
//
// If no warehouse can cover the order, ok is false and the shortfalls of the
// closest warehouse (fewest short lines, earliest in the search order on a
// tie) are returned.
func Allocate(lines []Line, warehouses []string, available map[string]map[string]int, preferred string) (code string, short []Shortfall, ok bool) {
	order := searchOrder(warehouses, preferred)
	if len(order) == 0 {
		for _, l := range lines {
			short = append(short, Shortfall{SKU: l.SKU, Requested: l.Quantity})
		}
		return "", short, false
	}

	var best []Shortfall
	for i, wh := range order {
		s := shortfalls(lines, available[wh])
		if len(s) == 0 {
			return wh, nil, true
		}
		if i == 0 || len(s) < len(best) {
			best = s
		}
	}
	return "", best, false
}

func searchOrder(warehouses []string, preferred string) []string {
	order := append([]string(nil), warehouses...)
	sort.Strings(order)
	if preferred == "" {
		return order
	}
	for i, wh := range order {
		if wh == preferred {
			copy(order[1:i+1], order[:i])
			order[0] = preferred
			break
		}
	}
	return order
}

func shortfalls(lines []Line, stock map[string]int) []Shortfall {
	var out []Shortfall
	for _, l := range lines {
		if have := stock[l.SKU]; have < l.Quantity {
			if have < 0 {
				have = 0
			}
			out = append(out, Shortfall{SKU: l.SKU, Requested: l.Quantity, Available: have})
		}
	}
	return out
}
