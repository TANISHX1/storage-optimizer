package main

import (
	"image/color"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/theme"
)

// dentryTheme provides a crisp dark cross-distro native appearance.
type dentryTheme struct{}

var _ fyne.Theme = (*dentryTheme)(nil)

func (dentryTheme) Color(name fyne.ThemeColorName, _ fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNameBackground:
		return color.NRGBA{R: 16, G: 18, B: 22, A: 255}
	case theme.ColorNameButton:
		return color.NRGBA{R: 38, G: 42, B: 52, A: 255}
	case theme.ColorNameInputBackground:
		return color.NRGBA{R: 26, G: 29, B: 36, A: 255}
	case theme.ColorNamePrimary:
		return color.NRGBA{R: 48, G: 140, B: 255, A: 255}
	case theme.ColorNameForeground:
		return color.NRGBA{R: 236, G: 240, B: 246, A: 255}
	case theme.ColorNamePlaceHolder:
		return color.NRGBA{R: 138, G: 146, B: 162, A: 255}
	case theme.ColorNameSeparator:
		return color.NRGBA{R: 46, G: 52, B: 64, A: 255}
	case theme.ColorNameMenuBackground, theme.ColorNameOverlayBackground:
		return color.NRGBA{R: 24, G: 27, B: 34, A: 255}
	case theme.ColorNameSuccess:
		return color.NRGBA{R: 48, G: 209, B: 88, A: 255}
	case theme.ColorNameWarning:
		return color.NRGBA{R: 255, G: 159, B: 10, A: 255}
	case theme.ColorNameError:
		return color.NRGBA{R: 255, G: 69, B: 58, A: 255}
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
		return 8
	case theme.SizeNameText:
		return 13
	default:
		return theme.DefaultTheme().Size(name)
	}
}
