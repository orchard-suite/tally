// Package agents is what AI agent work costs: the records a machine's
// shipper posts, the store that keeps them, the prices that turn tokens
// into dollars, and the day report the board draws.
package agents

import "github.com/orchard-suite/tally/usage"

// The batch a machine posts is the usage package's; these are its names
// here.
type (
	Batch           = usage.Batch
	Bucket          = usage.Bucket
	Conversation    = usage.Conversation
	Installed       = usage.Installed
	InstalledPlugin = usage.InstalledPlugin
	Listing         = usage.Listing
	Setup           = usage.Setup
	SetupPart       = usage.SetupPart
	SkillTokens     = usage.SkillTokens
	Tokens          = usage.Tokens
	Turn            = usage.Turn
	Use             = usage.Use
	Work            = usage.Work
)

const (
	Child            = usage.Child
	Lead             = usage.Lead
	MaxInstalled     = usage.MaxInstalled
	MaxListings      = usage.MaxListings
	MaxParts         = usage.MaxParts
	MaxRecords       = usage.MaxRecords
	PartHarness      = usage.PartHarness
	PartHook         = usage.PartHook
	PartInstructions = usage.PartInstructions
	PartServer       = usage.PartServer
	PartSkill        = usage.PartSkill
	PartSystem       = usage.PartSystem
	PartTool         = usage.PartTool
	UseCommand       = usage.UseCommand
	UseSkill         = usage.UseSkill
	UseTool          = usage.UseTool
)
