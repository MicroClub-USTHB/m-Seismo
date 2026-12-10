package symbols

import (
	"go.uber.org/fx"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/httpx"
)

// Module provides the symbols Service and its HTTP routes.
var Module = fx.Module("symbols",
	fx.Provide(
		NewService,
		httpx.AsRoutes(NewHandler),
	),
)
