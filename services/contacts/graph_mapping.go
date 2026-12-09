// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
)

// Between a Graph contact's properties and what the app shows (GraphContactMapping.swift). Graph
// has no e-mail labels (they read as "other"), one mobile number, and one home, work and other
// address; the editor offers no more than that for a Graph account, so writing drops nothing it
// showed.

// GraphDetails is what the app shows of a Graph contact.
func GraphDetails(f graph.ContactFields) model.ContactDetails {
	var phones []model.Labeled
	if f.MobilePhone != "" {
		phones = append(phones, model.Labeled{Label: "mobile", Value: f.MobilePhone})
	}
	for _, p := range f.BusinessPhones {
		phones = append(phones, model.Labeled{Label: "work", Value: p})
	}
	for _, p := range f.HomePhones {
		phones = append(phones, model.Labeled{Label: "home", Value: p})
	}
	var addresses []model.PostalAddress
	for _, a := range []struct {
		label string
		at    *graph.Address
	}{{"home", f.Home}, {"work", f.Business}, {"other", f.Other}} {
		if a.at != nil {
			addresses = append(addresses, model.PostalAddress{Label: a.label, Street: a.at.Street, Locality: a.at.City,
				Region: a.at.State, PostalCode: a.at.PostalCode, Country: a.at.CountryOrRegion})
		}
	}
	var emails []model.Labeled
	for _, e := range f.Emails {
		emails = append(emails, model.Labeled{Label: "other", Value: e})
	}
	return model.ContactDetails{GivenName: f.GivenName, FamilyName: f.Surname, DisplayName: f.DisplayName,
		Organization: f.CompanyName, Title: f.JobTitle, Note: f.PersonalNotes, Emails: emails, Phones: phones,
		Addresses: addresses}
}

// GraphFields is the Graph properties of what the app shows. The first mobile number is Graph's
// mobile; a further one, and any other label but home, is a work number. The first address of
// each label is kept; one of an unknown label is "other". At most three addresses go.
func GraphFields(d model.ContactDetails) graph.ContactFields {
	f := graph.ContactFields{GivenName: d.GivenName, Surname: d.FamilyName, DisplayName: d.DisplayName,
		CompanyName: d.Organization, JobTitle: d.Title, PersonalNotes: d.Note}
	for _, e := range d.Emails {
		if e.Value != "" && len(f.Emails) < 3 {
			f.Emails = append(f.Emails, e.Value)
		}
	}
	for _, p := range d.Phones {
		switch {
		case p.Value == "":
		case (p.Label == "mobile" || p.Label == "cell") && f.MobilePhone == "":
			f.MobilePhone = p.Value
		case p.Label == "home":
			f.HomePhones = append(f.HomePhones, p.Value)
		default:
			f.BusinessPhones = append(f.BusinessPhones, p.Value)
		}
	}
	for _, a := range d.Addresses {
		g := &graph.Address{Street: a.Street, City: a.Locality, State: a.Region, PostalCode: a.PostalCode,
			CountryOrRegion: a.Country}
		switch a.Label {
		case "home":
			if f.Home == nil {
				f.Home = g
			}
		case "work":
			if f.Business == nil {
				f.Business = g
			}
		default:
			if f.Other == nil {
				f.Other = g
			}
		}
	}
	return f
}
