package main

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/nyaruka/phonenumbers/v2"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

type diallingRegion struct {
	Code string
	Name string
}

var diallingRegions = sync.OnceValue(func() []diallingRegion {
	regions := phonenumbers.GetSupportedRegions()
	result := make([]diallingRegion, 0, len(regions))
	names := display.English.Regions()
	for code := range regions {
		name := code
		if region, err := language.ParseRegion(code); err == nil {
			if label := names.Name(region); label != "" {
				name = label
			}
		}
		result = append(result, diallingRegion{Code: code, Name: name})
	}
	slices.SortFunc(result, func(a, b diallingRegion) int { return strings.Compare(a.Name, b.Name) })
	return result
})

func supportedDiallingRegion(code string) bool {
	return phonenumbers.GetCountryCodeForRegion(code) != 0
}

var diallingDigits = regexp.MustCompile(`^[0-9]{7,15}$`)

func outgoingNumber(user, region string) (string, bool) {
	switch {
	case strings.HasPrefix(user, "+") || strings.HasPrefix(user, "00"):
		digits := user[1:]
		if user[0] == '0' {
			digits = user[2:]
		}
		if !diallingDigits.MatchString(digits) || digits[0] == '0' {
			return "", false
		}
		user, region = "+"+digits, "ZZ"
	case region == "" || !diallingDigits.MatchString(user):
		return "", false
	}

	number, err := phonenumbers.Parse(user, region)
	if err != nil || !phonenumbers.IsValidNumber(number) {
		return "", false
	}
	if region != "ZZ" && int(number.GetCountryCode()) != phonenumbers.GetCountryCodeForRegion(region) {
		return "", false
	}
	// E.164 numbers have at most 15 digits. The phone number library accepts
	// a few longer national numbers (found by FuzzOutgoingNumber), which
	// cannot be dialled internationally.
	formatted := phonenumbers.Format(number, phonenumbers.E164)
	if len(formatted) > 16 {
		return "", false
	}
	return formatted, true
}
