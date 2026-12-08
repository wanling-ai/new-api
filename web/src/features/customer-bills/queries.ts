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
import { keepPreviousData, queryOptions, useQuery } from '@tanstack/react-query'

import { getUser } from '@/features/users/api'
import { requireServerSuccess } from '@/lib/server-error-message'

import { getBill, getBillingStatus, listBills } from './api'

export function customerBillKey(userID: number) {
  return ['customer-bills', userID] as const
}

export function billingStatusOptions(userID: number) {
  return queryOptions({
    queryKey: [...customerBillKey(userID), 'status'],
    queryFn: () => getBillingStatus(userID),
    refetchOnMount: 'always',
    refetchOnWindowFocus: 'always',
  })
}

export function billListOptions(userID: number, page: number) {
  return queryOptions({
    queryKey: [...customerBillKey(userID), 'list', page],
    queryFn: () => listBills(userID, page),
    placeholderData: keepPreviousData,
    refetchOnWindowFocus: 'always',
  })
}

export function issuedBillPeriodsOptions(userID: number) {
  return queryOptions({
    queryKey: [...customerBillKey(userID), 'issued-periods'],
    queryFn: async () => {
      const pageSize = 100
      const first = await listBills(userID, 1, pageSize)
      const bills = [...first.items]
      for (let page = 2; page <= Math.ceil(first.total / pageSize); page++) {
        const more = await listBills(userID, page, pageSize)
        bills.push(...more.items)
      }
      return bills.map(({ id, number, start, end }) => ({
        id,
        number,
        start,
        end,
      }))
    },
    refetchOnWindowFocus: 'always',
  })
}

export function billDetailOptions(userID: number, billID: number) {
  return queryOptions({
    queryKey: [...customerBillKey(userID), 'bill', billID],
    queryFn: () => getBill(userID, billID),
    refetchOnWindowFocus: 'always',
  })
}

export function useBillingCustomerName(userID: number): string {
  const customer = useQuery({
    queryKey: ['users', 'detail', userID],
    queryFn: async () =>
      requireServerSuccess(await getUser(userID)).data ?? null,
    meta: { errorToast: false },
  })
  return customer.data?.username || `#${userID}`
}
