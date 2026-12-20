package catalog

import (
	"slices"
	"sort"
	"strings"
)

// indiaStates are India's 28 states and 8 union territories, with the older
// or directory spellings that name them. A search with no city, area or PIN
// code is scoped to one of them, so it never reads all of India.
var indiaStates = []struct {
	name    string
	aliases []string
}{
	{"Andaman and Nicobar Islands", []string{"andaman and nicobar", "andaman nicobar"}},
	{"Andhra Pradesh", nil},
	{"Arunachal Pradesh", nil},
	{"Assam", nil},
	{"Bihar", nil},
	{"Chandigarh", nil},
	{"Chhattisgarh", []string{"chattisgarh"}},
	{"Dadra and Nagar Haveli and Daman and Diu", []string{"the dadra and nagar haveli and daman and diu", "dadra and nagar haveli", "daman and diu"}},
	{"Delhi", []string{"nct of delhi"}},
	{"Goa", nil},
	{"Gujarat", nil},
	{"Haryana", nil},
	{"Himachal Pradesh", nil},
	{"Jammu and Kashmir", []string{"jammu kashmir"}},
	{"Jharkhand", nil},
	{"Karnataka", nil},
	{"Kerala", nil},
	{"Ladakh", nil},
	{"Lakshadweep", nil},
	{"Madhya Pradesh", nil},
	{"Maharashtra", nil},
	{"Manipur", nil},
	{"Meghalaya", nil},
	{"Mizoram", nil},
	{"Nagaland", nil},
	{"Odisha", []string{"orissa"}},
	{"Puducherry", []string{"pondicherry"}},
	{"Punjab", nil},
	{"Rajasthan", nil},
	{"Sikkim", nil},
	{"Tamil Nadu", nil},
	{"Telangana", nil},
	{"Tripura", nil},
	{"Uttar Pradesh", nil},
	{"Uttarakhand", []string{"uttaranchal"}},
	{"West Bengal", nil},
}

// stateByName maps every normalised name and alias to the state's place ID.
var stateByName = func() map[string]string {
	m := map[string]string{}
	for _, s := range indiaStates {
		id := "state:" + slug(s.name)
		m[normalise(s.name)] = id
		for _, a := range s.aliases {
			m[normalise(a)] = id
		}
	}
	return m
}()

// StateID is the place ID of the state or union territory named s (any
// casing or punctuation, older names such as Orissa accepted), or "" when s
// names none.
func StateID(s string) string { return stateByName[normalise(s)] }

// statePlaces are the searchable state places.
func statePlaces() []*Place {
	out := make([]*Place, 0, len(indiaStates))
	for _, s := range indiaStates {
		out = append(out, &Place{Kind: "state", ID: "state:" + slug(s.name), Name: s.name, State: s.name})
	}
	return out
}

// States lists every state and union territory, by name.
func (d *Dictionary) States() []*Place {
	if d == nil {
		return []*Place{}
	}
	out := make([]*Place, 0, len(indiaStates))
	for _, s := range indiaStates {
		if p, ok := d.byID["state:"+slug(s.name)]; ok {
			out = append(out, p)
		}
	}
	return out
}

// PrimeCities are the n most popular curated cities, the first choices of
// the search area picker.
func (d *Dictionary) PrimeCities(n int) []*Place {
	if d == nil || n <= 0 {
		return []*Place{}
	}
	var list []*Place
	for _, p := range d.places {
		if p.Kind == "city" {
			list = append(list, p)
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Popularity != list[j].Popularity {
			return list[i].Popularity > list[j].Popularity
		}
		return strings.Compare(list[i].Name, list[j].Name) < 0
	})
	return slices.Clip(append([]*Place{}, list[:min(n, len(list))]...))
}
