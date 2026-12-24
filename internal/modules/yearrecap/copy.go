package yearrecap

import "github.com/Bengo-Hub/httpware/recap"

// Wording of ordering's own card keys. Shared keys (revenue, orders, top_items, best_month and
// the rest) are worded in httpware/recap so every service says them alike.
func init() {
	recap.RegisterCopy("online_deliveries",
		recap.Copy{Title: "Delivered", Caption: "{display} orders went out for delivery."},
		recap.Copy{Title: "Zilizopelekwa", Caption: "Oda {display} zilipelekwa kwa wateja."})
	recap.RegisterCopy("online_pickups",
		recap.Copy{Title: "Picked up", Caption: "{display} orders were collected by customers."},
		recap.Copy{Title: "Zilizochukuliwa", Caption: "Oda {display} zilichukuliwa na wateja."})
	recap.RegisterCopy("online_top_area",
		recap.Copy{Title: "Top delivery area", Caption: "{label} got the most deliveries: {display}."},
		recap.Copy{Title: "Eneo lenye oda nyingi", Caption: "{label} lilipokea oda nyingi zaidi: {display}."})
	recap.RegisterCopy("online_my_orders",
		recap.Copy{Title: "Your orders", Caption: "You ordered {display} times in {year}."},
		recap.Copy{Title: "Oda zako", Caption: "Uliagiza mara {display} mwaka {year}."})
	recap.RegisterCopy("online_my_deliveries",
		recap.Copy{Title: "Delivered to you", Caption: "{display} of your orders came to your door."},
		recap.Copy{Title: "Zilizokufikia", Caption: "Oda zako {display} zilikufikia mlangoni."})
	recap.RegisterCopy("online_first_order",
		recap.Copy{Title: "Where it started", Caption: "Your first order this year was on {label}."},
		recap.Copy{Title: "Ilipoanzia", Caption: "Oda yako ya kwanza mwaka huu ilikuwa {label}."})
}
