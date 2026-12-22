package broker

// Sweep runs one janitor pass now (tests drive expiry on a fake clock).
func (b *Broker) Sweep() { b.sweep() }
