package pythoncatalog

// ExternalPythonRoute is the documented command route for system or project Python environments.
const ExternalPythonRoute = "external -- python3"

// The full inventory names everything in the image. Every page that points to it uses InventoryCommand.
const (
	InventorySubcommand = "help"
	InventoryCommand    = "python -m " + ModulePip + " " + InventorySubcommand
)
