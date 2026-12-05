package traffic

import (
	"math/rand/v2"
	"time"
)

// Sanctioned is a counterparty the simulated screening of `make run` vetoes
// (devstack.ScreeningDeny, which console-dev checks it against).
const Sanctioned = "Evil Corp"

// Personas is the population of `make run`. Amounts are in cents of the
// rail's asset.
var Personas = []*Persona{
	{
		Name: "salaried", Count: 4,
		About: "Salary on the first of the month, rent on the third, a payment on one day in three.",
		Moves: func(r *rand.Rand, day int) []Move {
			var m []Move
			switch day % 30 {
			case 0:
				m = append(m, Move{At: at(r), Amount: 2800_00, Counterparty: "ACME Payroll", Text: "Salary"})
			case 2:
				m = append(m, Move{At: at(r), Out: true, Amount: 950_00, Counterparty: "Hausverwaltung Nord", Text: "Rent"})
			}
			if r.IntN(3) == 0 {
				m = append(m, spend(r, 10, 80))
			}
			return m
		},
	},
	{
		Name: "daily", Count: 3,
		About: "Uses the account every day: one to four small payments, salary and rent once a month.",
		Moves: func(r *rand.Rand, day int) []Move {
			var m []Move
			switch day % 30 {
			case 0:
				m = append(m, Move{At: at(r), Amount: 2200_00, Counterparty: "Stadtwerke Payroll", Text: "Salary"})
			case 1:
				m = append(m, Move{At: at(r), Out: true, Amount: 700_00, Counterparty: "Hausverwaltung Nord", Text: "Rent"})
			}
			for range 1 + r.IntN(4) {
				m = append(m, spend(r, 3, 40))
			}
			return m
		},
	},
	{
		Name: "dormant", Count: 3,
		About: "Rarely uses the account: a payment about every six weeks, in or out.",
		Moves: func(r *rand.Rand, _ int) []Move {
			if r.IntN(45) != 0 {
				return nil
			}
			if r.IntN(2) == 0 {
				return []Move{{At: at(r), Amount: eur(r, 20, 200), Counterparty: "Erika Mustermann", Text: "Gift"}}
			}
			return []Move{spend(r, 10, 50)}
		},
	},
	{
		Name: "overdrawn", Count: 2, OverdraftLimit: 500_00,
		About: "Spends more than the salary: into the overdraft by mid-month, refused at its limit until the next salary.",
		Moves: func(r *rand.Rand, day int) []Move {
			var m []Move
			switch day % 30 {
			case 0:
				m = append(m, Move{At: at(r), Amount: 1500_00, Counterparty: "Lagerhaus Payroll", Text: "Salary"})
			case 1:
				m = append(m, Move{At: at(r), Out: true, Amount: 800_00, Counterparty: "Hausverwaltung Nord", Text: "Rent"})
			}
			for range 1 + r.IntN(3) {
				m = append(m, spend(r, 15, 60))
			}
			return m
		},
	},
	{
		Name: "mule", Count: 1,
		About: "The pattern of a money mule: on one day in ten several payments just under 10,000 come in from strangers within the hour, one in four from a sanctioned name, and nearly all of it leaves at once.",
		Moves: func(r *rand.Rand, _ int) []Move {
			if r.IntN(10) != 0 {
				return nil
			}
			t := 8*time.Hour + time.Duration(r.Int64N(int64(10*time.Hour)))
			var m []Move
			var sum int64
			for i := range 3 + r.IntN(4) {
				amount := eur(r, 900, 9900)
				sum += amount
				m = append(m, Move{At: t + time.Duration(i)*10*time.Minute, Amount: amount, Counterparty: strangers[r.IntN(len(strangers))], Text: "Invoice"})
			}
			if r.IntN(4) == 0 {
				m[0].Counterparty = Sanctioned
			}
			return append(m, Move{At: t + 90*time.Minute, Out: true, Amount: sum * 95 / 100, Counterparty: "Offshore Holdings Ltd", Text: "Transfer"})
		},
	},
	{
		Name: "shop", Count: 2, Legal: true,
		About: "A small company: the card acquirer pays out the day's takings every day but Sunday, a supplier is paid once a week, wages and rent leave at the start of the month.",
		Moves: func(r *rand.Rand, day int) []Move {
			var m []Move
			if day%7 != 6 {
				m = append(m, Move{At: at(r), Amount: eur(r, 400, 1400), Counterparty: "CardPay Acquiring", Text: "Settlement"})
			}
			if day%7 == 2 {
				m = append(m, Move{At: at(r), Out: true, Amount: eur(r, 1500, 3000), Counterparty: "Grosshandel Sued", Text: "Invoice"})
			}
			switch day % 30 {
			case 0:
				for _, employee := range []string{"Anna Gruber", "Jan Novak"} {
					m = append(m, Move{At: at(r), Out: true, Amount: 2100_00, Counterparty: employee, Text: "Wages"})
				}
			case 2:
				m = append(m, Move{At: at(r), Out: true, Amount: 1800_00, Counterparty: "Hausverwaltung Nord", Text: "Rent"})
			}
			return m
		},
	},
}

var (
	shops     = []string{"Billa", "Spar", "Wiener Linien", "Apotheke am Platz", "Cafe Central", "Tankstelle West", "Buchhandlung Frick", "Netflix"}
	strangers = []string{"J. Doe", "M. Rossi", "A. Novak", "P. Silva", "K. Tanaka", "L. Dubois"}
)

// at is a time of day between 06:00 and 22:00.
func at(r *rand.Rand) time.Duration {
	return 6*time.Hour + time.Duration(r.Int64N(int64(lastMove-6*time.Hour)))
}

// eur is an amount of at least lo and less than hi euros, in cents.
func eur(r *rand.Rand, lo, hi int64) int64 { return lo*100 + r.Int64N((hi-lo)*100) }

func spend(r *rand.Rand, lo, hi int64) Move {
	return Move{At: at(r), Out: true, Amount: eur(r, lo, hi), Counterparty: shops[r.IntN(len(shops))], Text: "Purchase"}
}
