#!/usr/bin/env python3
"""Generate the Platform PWA + Android launcher icons.

The artwork is drawn locally with Pillow (no external assets, fonts or network):
a blue terminal monitor with a `>_` prompt on the PWA's dark (#111827) palette.
Run from anywhere; paths are resolved from the repository root:

    python3 scripts/android-icons.py

Outputs (checked into the repository so builds do not require Pillow):
  client/public/icons/*.png        PWA icons (any + maskable) and apple touch icon
  client/public/favicon.ico        multi-size favicon
  android/app/src/main/res/mipmap-*/ic_launcher*.png
      legacy launcher icons, round icons and adaptive-icon foreground layers
"""

from __future__ import annotations

import os
from pathlib import Path

from PIL import Image, ImageDraw, ImageFilter

ROOT = Path(__file__).resolve().parent.parent

# Palette mirrored from client/src/styles.css.
BG_TOP = "#182033"
BG_BOTTOM = "#0b1020"
ACCENT_FROM = "#3b82f6"
ACCENT_TO = "#60a5fa"
SCREEN = "#0b1020"
PROMPT = "#e6eaf2"

# Draw the vector-ish artwork on a 1024 design grid, supersampled 2x, then
# downsample per output. Shapes use a 1024 coordinate space.
DESIGN = 1024
SS = 2048


def _scaled_box(x0: float, y0: float, x1: float, y1: float, s: float) -> list[float]:
    return [x0 * s, y0 * s, x1 * s, y1 * s]


def _vertical_gradient(size: int, top: str, bottom: str) -> Image.Image:
    grad = Image.new("RGB", (1, 2))
    grad.putpixel((0, 0), _rgb(top))
    grad.putpixel((0, 1), _rgb(bottom))
    return grad.resize((size, size), Image.BICUBIC)


def _rgb(value: str) -> tuple[int, int, int]:
    value = value.lstrip("#")
    return tuple(int(value[i : i + 2], 16) for i in (0, 2, 4))  # type: ignore[return-value]


def _background() -> Image.Image:
    """Full-bleed dark gradient with a soft accent glow behind the monitor."""
    img = _vertical_gradient(SS, BG_TOP, BG_BOTTOM).convert("RGBA")

    glow = Image.new("RGBA", (SS, SS), (0, 0, 0, 0))
    gd = ImageDraw.Draw(glow)
    s = SS / DESIGN
    gd.ellipse(
        _scaled_box(512 - 420, 500 - 420, 512 + 420, 500 + 420, s),
        fill=(*_rgb(ACCENT_TO), 42),
    )
    glow = glow.filter(ImageFilter.GaussianBlur(120 * s))
    img.alpha_composite(glow)
    return img


def _round_line(
    draw: ImageDraw.ImageDraw,
    p1: tuple[float, float],
    p2: tuple[float, float],
    width: float,
    fill: tuple[int, int, int],
) -> None:
    draw.line([p1, p2], fill=fill, width=int(round(width)))
    r = width / 2.0
    for x, y in (p1, p2):
        draw.ellipse([x - r, y - r, x + r, y + r], fill=fill)


def _draw_glyph(img: Image.Image, scale: float) -> None:
    """Draw the monitor + `>_` prompt centered on the canvas.

    `scale` is relative to the 1024 design grid; the canvas is SS x SS.
    """
    s = (SS / DESIGN) * scale

    def p(x: float, y: float) -> tuple[float, float]:
        # Map a design-grid point anchored at the center (512, 512) into the
        # supersampled canvas, then apply the per-variant scale around center.
        return (SS / 2 + (x - DESIGN / 2) * s, SS / 2 + (y - DESIGN / 2) * s)

    draw = ImageDraw.Draw(img)
    base = _rgb(ACCENT_TO)

    # Stand: neck + foot (under the monitor body).
    neck = [*p(462, 664), *p(562, 756)]
    draw.rounded_rectangle(neck, radius=int(24 * s), fill=base)
    foot = [*p(356, 744), *p(668, 788)]
    draw.rounded_rectangle(foot, radius=int(22 * s), fill=base)

    # Monitor body, filled with an accent gradient through a rounded mask.
    body = [*p(222, 244), *p(802, 692)]
    radius = int(58 * s)
    mask = Image.new("L", (SS, SS), 0)
    ImageDraw.Draw(mask).rounded_rectangle(body, radius=radius, fill=255)
    accent = _vertical_gradient(SS, ACCENT_FROM, ACCENT_TO).convert("RGBA")
    img.paste(accent, (0, 0), mask)

    # Screen.
    screen = [*p(262, 284), *p(762, 652)]
    draw.rounded_rectangle(screen, radius=int(30 * s), fill=_rgb(SCREEN))

    # Prompt: `>` chevron and `_` cursor, thick strokes with round caps.
    stroke = 38
    prompt = _rgb(PROMPT)
    chevron = [p(360, 384), p(458, 468), p(360, 552)]
    _round_line(draw, chevron[0], chevron[1], stroke * s, prompt)
    _round_line(draw, chevron[1], chevron[2], stroke * s, prompt)
    joint = stroke * s / 2.0
    draw.ellipse(
        [chevron[1][0] - joint, chevron[1][1] - joint, chevron[1][0] + joint, chevron[1][1] + joint],
        fill=prompt,
    )
    _round_line(draw, p(524, 552), p(662, 552), stroke * s, prompt)


def render(
    size: int,
    *,
    glyph_scale: float = 1.0,
    background: bool = True,
    round_mask: bool = False,
) -> Image.Image:
    """Render one square icon at `size` px."""
    if background:
        img = _background()
    else:
        img = Image.new("RGBA", (SS, SS), (0, 0, 0, 0))

    _draw_glyph(img, glyph_scale)

    if round_mask:
        mask = Image.new("L", (SS, SS), 0)
        ImageDraw.Draw(mask).ellipse([0, 0, SS - 1, SS - 1], fill=255)
        img.putalpha(mask)

    return img.resize((size, size), Image.LANCZOS)


def _save(img: Image.Image, path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    img.save(path, format="PNG", optimize=True)
    print(f"wrote {path.relative_to(ROOT)} ({path.stat().st_size} bytes, {img.size[0]}x{img.size[1]})")


def main() -> None:
    icons = ROOT / "client" / "public" / "icons"

    # PWA "any" icons. The mark is kept at full size; the dark gradient is
    # full-bleed so launchers may apply their own shape without letterboxing.
    for size in (48, 72, 96, 144, 192, 512):
        _save(render(size, glyph_scale=1.0), icons / f"icon-{size}.png")

    # Maskable icons: keep the glyph comfortably inside the 80% safe circle.
    for size in (192, 512):
        _save(render(size, glyph_scale=0.95), icons / f"maskable-{size}.png")

    # iOS does not use the web manifest icons; provide the conventional size.
    _save(render(180, glyph_scale=0.94, round_mask=False), icons / "apple-touch-icon-180.png")

    # Multi-resolution favicon. The mark is slightly larger for tiny sizes.
    favicon_src = render(256, glyph_scale=1.1)
    favicon_path = ROOT / "client" / "public" / "favicon.ico"
    favicon_src.save(
        favicon_path,
        format="ICO",
        sizes=[(16, 16), (24, 24), (32, 32), (48, 48), (64, 64)],
    )
    print(f"wrote {favicon_path.relative_to(ROOT)} ({favicon_path.stat().st_size} bytes)")

    # Android legacy launcher icons (48dp at mdpi .. 192dp at xxxhdpi).
    res = ROOT / "android" / "app" / "src" / "main" / "res"
    legacy = {"mdpi": 48, "hdpi": 72, "xhdpi": 96, "xxhdpi": 144, "xxxhdpi": 192}
    for density, size in legacy.items():
        _save(render(size, glyph_scale=1.0), res / f"mipmap-{density}" / "ic_launcher.png")
        _save(
            render(size, glyph_scale=0.86, round_mask=True),
            res / f"mipmap-{density}" / "ic_launcher_round.png",
        )

    # Adaptive-icon foreground layer: 108dp canvas, artwork confined to the
    # 66dp safe zone (glyph scale ~0.62 of the design circle).
    foreground = {"mdpi": 108, "hdpi": 162, "xhdpi": 216, "xxhdpi": 324, "xxxhdpi": 432}
    for density, size in foreground.items():
        _save(
            render(size, glyph_scale=0.78, background=False),
            res / f"mipmap-{density}" / "ic_launcher_foreground.png",
        )


if __name__ == "__main__":
    main()
