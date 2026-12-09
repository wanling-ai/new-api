/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import type { CustomerBill } from './api'

const BEIJING_OFFSET = 8 * 3_600_000

export function billDate(unix: number): string {
  return new Date(unix * 1000 + BEIJING_OFFSET).toISOString().slice(0, 10)
}

export function formatBillCNY(
  quota: string | number,
  cnyPerQuota: string,
  precision = 2
): string {
  const [wholeRate, fractionalRate = ''] = cnyPerQuota.split('.')
  const rate = BigInt(wholeRate + fractionalRate)
  const divisor = 10n ** BigInt(fractionalRate.length)
  const units = BigInt(quota)
  const scale = 10n ** BigInt(precision)
  const product = (units < 0n ? -units : units) * rate * scale
  const rounded = (product + divisor / 2n) / divisor
  const whole = new Intl.NumberFormat().format(rounded / scale)
  const fraction = (rounded % scale).toString().padStart(precision, '0')
  return `${units < 0n && rounded > 0n ? '-' : ''}¥${whole}.${fraction}`
}

export function formatBillPayment(cny: string): string {
  return formatBillCNY(cny.replace('.', ''), '0.01')
}

export function formatBilledConsumption(bill: CustomerBill): string {
  const quota = BigInt(bill.totals.quota) + BigInt(bill.carried_debt_quota ?? 0)
  return formatBillCNY(quota.toString(), bill.cny_per_quota, 6)
}
