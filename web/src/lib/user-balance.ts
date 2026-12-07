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
import type { AuthUser } from '@/stores/auth-store'

export function availableUserBalance(
  user?: Pick<
    AuthUser,
    'quota' | 'credit_limit' | 'credit_used' | 'wallet_reserved'
  > | null
): number {
  return (
    (user?.quota ?? 0) +
    Math.max(0, (user?.credit_limit ?? 0) - (user?.credit_used ?? 0)) -
    (user?.wallet_reserved ?? 0)
  )
}
