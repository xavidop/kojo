package app

// WaitAlerts waits for the alerts handed to the engine behind a webhook's
// answer.
func (a *App) WaitAlerts() { a.alertWork.Wait() }

// BuildAlerts is buildAlerts, which Build calls with the other surfaces.
func (a *App) BuildAlerts() error { return a.buildAlerts() }
