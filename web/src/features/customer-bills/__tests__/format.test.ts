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
import { describe, expect, it } from 'vitest'

import { billDate, formatBillCNY } from '../format'

describe('customer billing amounts and dates', () => {
  it('rounds the final currency amount half up without binary floating-point drift', () => {
    expect(formatBillCNY('1005', '0.001')).toBe('¥1.01')
    expect(formatBillCNY('-1005', '0.001')).toBe('-¥1.01')
    expect(formatBillCNY('24', '0.000001', 6)).toBe('¥0.000024')
  })

  it('shows billing dates in Beijing time across month boundaries', () => {
    expect(billDate(Date.parse('2026-12-31T16:00:00Z') / 1000)).toBe(
      '2027-01-01'
    )
  })
})
