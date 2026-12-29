package libbox

import "context"

// ResetDNS resets DNS transports and HTTP clients without tearing down active user TCP/UDP
// connections (unlike ResetNetwork, which invokes ConnectionManager.CloseAll()).
// Uses an already-canceled context with WaitStartedInstance so calls arriving while an instance
// is still in STARTING or STOPPING return immediately without racing router.Start()/Close().
func (s *CommandServer) ResetDNS() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	instance, err := s.StartedService.WaitStartedInstance(ctx)
	if err != nil || instance == nil || instance.Box() == nil {
		return
	}
	instance.Box().Router().ResetNetwork()
}
