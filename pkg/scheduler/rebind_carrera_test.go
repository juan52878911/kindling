package scheduler

import (
	"testing"
	"time"
)

// Reapuntar una sesión no toca la ruta que otra petición ya está usando.
func TestRebindNoTocaLaRutaEnUso(t *testing.T) {
	g := &Scheduler{routes: map[string]*sessionRoute{
		"s": {service: "svc", guestSID: "inv", machineID: "m1", ip: "192.0.2.2", lastUse: time.Now()},
	}}
	enUso := g.PeekRoute("s")
	g.rebind("s", &entry{machineID: "m1", ip: "192.0.2.9"})
	if enUso.IP() != "192.0.2.2" {
		t.Fatalf("la ruta en uso cambió a %s", enUso.IP())
	}
	if rt := g.PeekRoute("s"); rt.IP() != "192.0.2.9" || rt.GuestSID() != "inv" || rt.Service() != "svc" {
		t.Fatalf("la ruta nueva no es la esperada: %+v", rt)
	}
}
