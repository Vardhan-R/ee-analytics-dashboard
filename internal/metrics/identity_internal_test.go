package metrics

import "testing"

// Git e-mails a machine made up are linked by their local part only under strict conditions; names alone never link.
func TestMachineEmailMatch(t *testing.T) {
	b := &builder{byLocal: map[string][]int64{}, orgDomain: map[string]bool{}}
	add := func(id int64, name, mail string) {
		b.members = append(b.members, member{PersonID: id, Name: name, Mail: mail})
		local, domain, _ := splitEmail(mail)
		b.orgDomain[domain] = true
		k := normLocal(local)
		b.byLocal[k] = append(b.byLocal[k], id)
	}
	add(1, "Anupriya Singh", "anupriya.singh@example.com")
	add(2, "Ghufran Mahmood", "ghufran.mahmood@example.com")
	add(3, "Rohit Kumar", "rohit.k@example.com")
	add(4, "Sam One", "sam@example.com")
	add(5, "Sam Two", "s.am@example.com") // normalises to the same local part as person 4

	cases := []struct {
		email, name string
		want        int64
		method      string
	}{
		{"anupriya.singh@CTIPL-MAC-1377.local", "Anupriya Singh", 1, "machine_email_local_part"},
		{"ghufranmahmood@CTIPL-MAC-1410.local", "Ghufran Mahmood", 2, "machine_email_local_part"}, // dots ignored
		{"Rohit.K@192.168.1.4", "", 3, "machine_email_local_part"},                                // IP address
		{"rohit.k@Mac.lan", "R", 3, "machine_email_local_part"},
		{"rohit.k@host", "R", 3, "machine_email_local_part"},                                                           // no dot
		{"rohit.k@abts-north-dynamic-18.219.66.182.airtelbroadband.in", "Rohit Kumar", 3, "email_local_part_and_name"}, // ISP host name + same name
		{"rohit.k@abts-north-dynamic-18.219.66.182.airtelbroadband.in", "Someone Else", 0, ""},                         // ISP host name, other name
		{"anupriya.singh@other-company.com", "Different Name", 0, ""},                                                  // real domain, names differ
		{"anupriya.singh@example.com", "Anupriya Singh", 0, ""},                                                        // organisation domain: another account
		{"sam@laptop.local", "Sam One", 0, ""},                                                                         // ambiguous local part
		{"nobody@laptop.local", "Anupriya Singh", 0, ""},                                                               // name alone never links
		{"not-an-email", "Anupriya Singh", 0, ""},
	}
	for _, c := range cases {
		got, method, ok := b.machineEmailMatch(c.email, c.name)
		if c.want == 0 {
			if ok {
				t.Errorf("%s (%s): matched person %d by %s, want no match", c.email, c.name, got, method)
			}
			continue
		}
		if !ok || got != c.want || method != c.method {
			t.Errorf("%s (%s): got %d %q ok=%v, want %d %q", c.email, c.name, got, method, ok, c.want, c.method)
		}
	}
}
