"""Exact conversion between decimal strings and minor units, without floats."""

import re

_DIGITS = 36


def _check_scale(scale: int) -> None:
    if type(scale) is not int or not 0 <= scale <= 18:
        raise ValueError("scale must be an integer from 0 to 18")


def to_minor_units(decimal: str, scale: int) -> str:
    """to_minor_units("12.50", 2) is "1250". It never rounds."""
    _check_scale(scale)
    m = re.fullmatch(r"(-?)([0-9]+)(?:\.([0-9]+))?", decimal) if isinstance(decimal, str) else None
    if not m:
        raise ValueError('not a plain decimal string such as "12.50"')
    fraction = m[3] or ""
    if fraction[scale:].strip("0"):
        raise ValueError(f"more than {scale} decimal places")
    units = (m[2] + fraction[:scale].ljust(scale, "0")).lstrip("0") or "0"
    if len(units) > _DIGITS:
        raise ValueError(f"more than {_DIGITS} digits")
    return "0" if units == "0" else m[1] + units


def from_minor_units(amount: str, scale: int) -> str:
    """from_minor_units("1250", 2) is "12.50"."""
    _check_scale(scale)
    m = re.fullmatch(r"(-?)(0|[1-9][0-9]*)", amount) if isinstance(amount, str) else None
    if not m or amount == "-0":
        raise ValueError('not an integer string of minor units such as "1250"')
    if scale == 0:
        return amount
    digits = m[2].rjust(scale + 1, "0")
    return f"{m[1]}{digits[:-scale]}.{digits[-scale:]}"
