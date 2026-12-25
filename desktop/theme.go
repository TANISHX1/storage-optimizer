package main

import (
	"image/color"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/theme"
)

// Calm, native-Linux-inspired dark palette (similar to GNOME Libadwaita / KDE Breeze Dark).
// Designed for high contrast (WCAG AA+), restrained color usage, and zero harsh neon accents.
var (
	colWindowBg    = color.NRGBA{R: 0x1e, G: 0x1e, B: 0x1e, A: 0xff} // Base canvas
	colSidebarBg   = color.NRGBA{R: 0x24, G: 0x24, B: 0x24, A: 0xff} // Left navigation rail
	colCardBg      = color.NRGBA{R: 0x2a, G: 0x2a, B: 0x2a, A: 0xff} // Elevated card surface
	colCardHover   = color.NRGBA{R: 0x33, G: 0x33, B: 0x33, A: 0xff} // Hover / active nav row
	colInputBg     = color.NRGBA{R: 0x1c, G: 0x1c, B: 0x1c, A: 0xff} // Recessed input / track
	colBorder      = color.NRGBA{R: 0x3b, G: 0x3b, B: 0x3b, A: 0xff} // Subtle 1px hairline border
	colSeparator   = color.NRGBA{R: 0x32, G: 0x32, B: 0x32, A: 0xff} // Quiet divider line

	// Text hierarchy (high legibility on both #1e1e1e and #2a2a2a)
	colTextPrimary   = color.NRGBA{R: 0xf2, G: 0xf2, B: 0xf2, A: 0xff} // ~13.8:1 on card
	colTextSecondary = color.NRGBA{R: 0xb6, G: 0xbc, B: 0xc4, A: 0xff} // ~7.1:1 on card
	colTextMuted     = color.NRGBA{R: 0x8e, G: 0x95, B: 0x9f, A: 0xff} // ~4.6:1 on card

	// Restrained semantic accents (used sparingly)
	colAccent      = color.NRGBA{R: 0x35, G: 0x84, B: 0xe4, A: 0xff} // Libadwaita slate blue
	colAccentSoft  = color.NRGBA{R: 0x35, G: 0x84, B: 0xe4, A: 0x2b} // Subtle selection tint
	colSuccess     = color.NRGBA{R: 0x57, G: 0xc2, B: 0x7d, A: 0xff} // Calm green (online / reclaimable)
	colWarning     = color.NRGBA{R: 0xd9, G: 0xa4, B: 0x41, A: 0xff} // Muted ochre (stale / warning)
	colDanger      = color.NRGBA{R: 0xd9, G: 0x5c, B: 0x5c, A: 0xff} // Muted red (destructive)
	colDuplicate   = color.NRGBA{R: 0x8f, G: 0x83, B: 0xd8, A: 0xff} // Muted slate-violet (duplicates / forecast)
	colSystem      = color.NRGBA{R: 0x6f, G: 0x76, B: 0x80, A: 0xff} // Neutral slate gray (system protected)
	colTrackEmpty  = color.NRGBA{R: 0x38, G: 0x38, B: 0x38, A: 0xff} // Unfilled bar track
	colGridLine    = color.NRGBA{R: 0x34, G: 0x36, B: 0x3a, A: 0xff} // Subtle chart gridlines
)

// dentryTheme implements a clean, accessible native-Linux dark theme for Fyne v2.
type dentryTheme struct{}

var _ fyne.Theme = (*dentryTheme)(nil)

func (dentryTheme) Color(name fyne.ThemeColorName, _ fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNameBackground:
		return colWindowBg
	case theme.ColorNameButton:
		return color.NRGBA{R: 0x36, G: 0x36, B: 0x36, A: 0xff}
	case theme.ColorNameDisabledButton:
		return color.NRGBA{R: 0x26, G: 0x26, B: 0x26, A: 0xff}
	case theme.ColorNameInputBackground:
		return colInputBg
	case theme.ColorNameInputBorder:
		return colBorder
	case theme.ColorNamePrimary:
		return colAccent
	case theme.ColorNameFocus:
		return color.NRGBA{R: 0x35, G: 0x84, B: 0xe4, A: 0x88}
	case theme.ColorNameSelection:
		return colAccentSoft
	case theme.ColorNameHover:
		return color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0x10}
	case theme.ColorNameForeground:
		return colTextPrimary
	case theme.ColorNameForegroundOnPrimary:
		return color.White
	case theme.ColorNameForegroundOnSuccess:
		return color.NRGBA{R: 0x10, G: 0x18, B: 0x12, A: 0xff}
	case theme.ColorNameForegroundOnWarning:
		return color.NRGBA{R: 0x18, G: 0x14, B: 0x0a, A: 0xff}
	case theme.ColorNameForegroundOnError:
		return color.White
	case theme.ColorNamePlaceHolder:
		return colTextSecondary
	case theme.ColorNameDisabled:
		// Crucial fix: Fyne renders widget.LowImportance text with ColorNameDisabled.
		// Keep this readable (~5.0:1) so captions and footnotes never fade into the background.
		return colTextMuted
	case theme.ColorNameSeparator:
		return colSeparator
	case theme.ColorNameHeaderBackground:
		return colSidebarBg
	case theme.ColorNameMenuBackground, theme.ColorNameOverlayBackground:
		return color.NRGBA{R: 0x28, G: 0x28, B: 0x28, A: 0xff}
	case theme.ColorNameScrollBar:
		return color.NRGBA{R: 0x62, G: 0x62, B: 0x62, A: 0xff}
	case theme.ColorNameShadow:
		return color.NRGBA{R: 0x00, G: 0x00, B: 0x00, A: 0x55}
	case theme.ColorNameSuccess:
		return colSuccess
	case theme.ColorNameWarning:
		return colWarning
	case theme.ColorNameError:
		return colDanger
	default:
		return theme.DefaultTheme().Color(name, theme.VariantDark)
	}
}

func (dentryTheme) Font(style fyne.TextStyle) fyne.Resource {
	return theme.DefaultTheme().Font(style)
}

func (dentryTheme) Icon(name fyne.ThemeIconName) fyne.Resource {
	return theme.DefaultTheme().Icon(name)
}

func (dentryTheme) Size(name fyne.ThemeSizeName) float32 {
	switch name {
	case theme.SizeNamePadding:
		return 6
	case theme.SizeNameInnerPadding:
		return 10
	case theme.SizeNameText:
		return 13
	case theme.SizeNameCaptionText:
		return 11.5
	case theme.SizeNameHeadingText:
		return 18
	case theme.SizeNameSubHeadingText:
		return 14.5
	case theme.SizeNameInputRadius:
		return 6
	case theme.SizeNameSelectionRadius:
		return 6
	case theme.SizeNameInputBorder:
		return 1
	case theme.SizeNameSeparatorThickness:
		return 1
	default:
		return theme.DefaultTheme().Size(name)
	}
}
