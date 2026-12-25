const digits = 36;

function checkScale(scale: number): void {
  if (!Number.isInteger(scale) || scale < 0 || scale > 18) throw new RangeError("scale must be an integer from 0 to 18");
}

/** Converts a decimal string to minor units: toMinorUnits("12.50", 2) is "1250". It never rounds. */
export function toMinorUnits(decimal: string, scale: number): string {
  checkScale(scale);
  const m = typeof decimal === "string" ? /^(-?)([0-9]+)(?:\.([0-9]+))?$/.exec(decimal) : null;
  if (!m) throw new RangeError("not a plain decimal string such as \"12.50\"");
  const fraction = m[3] ?? "";
  if (/[1-9]/.test(fraction.slice(scale))) throw new RangeError(`more than ${scale} decimal places`);
  const units = (m[2] + fraction.slice(0, scale).padEnd(scale, "0")).replace(/^0+(?=[0-9])/, "");
  if (units.length > digits) throw new RangeError(`more than ${digits} digits`);
  return units === "0" ? "0" : m[1] + units;
}

/** Converts minor units to a decimal string: fromMinorUnits("1250", 2) is "12.50". */
export function fromMinorUnits(amount: string, scale: number): string {
  checkScale(scale);
  const m = typeof amount === "string" ? /^(-?)(0|[1-9][0-9]*)$/.exec(amount) : null;
  if (!m || amount === "-0") throw new RangeError("not an integer string of minor units such as \"1250\"");
  if (scale === 0) return amount;
  const all = m[2]!.padStart(scale + 1, "0");
  return `${m[1]}${all.slice(0, -scale)}.${all.slice(-scale)}`;
}
