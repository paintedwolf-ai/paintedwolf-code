"""Regenerate public PNG inputs using Ubuntu 24.04 Pillow, DejaVu Sans and Noto CJK."""
from pathlib import Path

LANGUAGES = {
    'eng': 'Summer meadow', 'deu': 'Sommerwiese', 'fra': 'Prairie fleurie', 'spa': 'Pradera verde',
    'rus': 'Летний луг', 'ara': 'مرج الربيع', 'jpn': '春の花', 'chi_sim': '春天的花',
}


def raster(path, text, size=28, angle=0, language='eng', dpi=150):
    from PIL import Image, ImageDraw, ImageFont
    font_path = '/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf'
    if language in ('jpn', 'chi_sim'):
        font_path = '/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc'
    font = ImageFont.truetype(font_path, size)
    if language == 'eng':
        lines = [text, 'Bright flowers grow in the meadow', 'Paths cross the quiet garden',
                 'Birds return at the end of winter', text]
    else:
        lines = [text + '   ' + text] * 5
    canvas = Image.new('L', (max(300, int(max(font.getlength(line) for line in lines)) + 70),
                             (size + 16) * len(lines) + 48), 255)
    draw = ImageDraw.Draw(canvas)
    for i, line in enumerate(lines):
        draw.text((30, 15 + i * (size + 16)), line, font=font, fill=0)
    canvas = canvas.rotate(angle, expand=True)
    canvas.save(path, dpi=(dpi, dpi))
    return canvas.size


ROTATION_ANGLES = (0, 90, 180, 270)
SCALE_SIZES = ((10, 72), (14, 96), (18, 120), (22, 150), (28, 200), (34, 240), (40, 300))


def expected_variants() -> list[tuple[str, str]]:
    """Return the canonical (label, language) fixture list produced by this generator."""
    variants = [(f"rotation-{angle}", "eng") for angle in ROTATION_ANGLES]
    variants += [(f"scale-{size}", "eng") for size, _ in SCALE_SIZES]
    variants += [(f"language-{lang}", lang) for lang in LANGUAGES]
    return variants


if __name__ == "__main__":
    directory = Path(__file__).resolve().parent
    for angle in ROTATION_ANGLES:
        raster(directory / f"rotation-{angle}.png", LANGUAGES["eng"], angle=angle)
    for size, dpi in SCALE_SIZES:
        raster(directory / f"scale-{size}.png", LANGUAGES["eng"], size=size, dpi=dpi)
    for language, phrase in LANGUAGES.items():
        raster(directory / f"language-{language}.png", phrase, 32, language=language)
