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
import { api } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

type Quota = string | number

export type BillDates = {
  start_date: string
  end_date: string
  due_date: string
}

export type BillLine = {
  model_name: string
  requests: number
  input_tokens: number
  output_tokens: number
  cache_read: number
  cache_write: number
  images: number
  seconds: number
  quota: Quota
  wallet_quota: Quota
  credit_quota: Quota
}

export type CustomerBill = {
  id: number
  user_id: number
  username: string
  number: string
  start: number
  end: number
  due: number
  issued_at: number
  cny_per_quota: string
  original_due_quota: Quota
  repaid_at_issue_quota: Quota
  historical_at_issue_quota: Quota
  earlier_at_issue_quota: Quota
  credit_limit_at_issue: Quota
  credit_available_at_issue: Quota
  outstanding_quota: Quota
  outstanding_cny: string
  payments_pending: boolean
  totals: BillLine
}

export type CustomerBillDetail = CustomerBill & {
  revision?: string
  lines: BillLine[]
  repaid_quota: Quota
  due_at_issue_cny: string
  repaid_at_issue_cny: string
  repaid_cny: string
  repaid_after_issue_cny: string
  historical_outstanding_quota: Quota
  adjustment_quota: Quota
  adjustment_credit_quota: Quota
  payments: {
    fund_entry_id: number
    created_at: number
    source: string
    quota: Quota
    applied_cny: string
  }[]
}

export type IssuedBillPeriod = Pick<
  CustomerBill,
  'id' | 'number' | 'start' | 'end'
>

export type BillingStatus = {
  started_at: number
  historical_outstanding_quota: Quota
  pending_repayment_quota: Quota
  payments_pending?: boolean
  credit_limit: Quota
  credit_used: Quota
  cny_per_quota: string
}

type BillPage = { items: CustomerBill[]; total: number }

export const BILL_PAGE_SIZE = 10

function customerBillURL(userID: number): string {
  return `/api/customer-bills/users/${userID}`
}

export async function getBillingStatus(userID: number): Promise<BillingStatus> {
  const response = await api.get(`${customerBillURL(userID)}/status`)
  requireServerSuccess(response.data)
  return response.data.data
}

export async function listBills(
  userID: number,
  page: number,
  pageSize = BILL_PAGE_SIZE
): Promise<BillPage> {
  const response = await api.get(`${customerBillURL(userID)}/`, {
    params: { p: page, page_size: pageSize },
  })
  requireServerSuccess(response.data)
  return response.data.data
}

export async function getBill(
  userID: number,
  billID: number
): Promise<CustomerBillDetail> {
  const response = await api.get(`${customerBillURL(userID)}/${billID}`)
  requireServerSuccess(response.data)
  return response.data.data
}

export async function buildBill(
  userID: number,
  dates: BillDates,
  preview: boolean,
  revision?: string
): Promise<CustomerBillDetail> {
  const response = await api.post(
    `${customerBillURL(userID)}${preview ? '/preview' : '/'}`,
    { ...dates, revision }
  )
  requireServerSuccess(response.data)
  return response.data.data
}

export async function downloadBill(
  bill: CustomerBill,
  language: string,
  detail: boolean
): Promise<void> {
  const response = await api.get<Blob>(
    `${customerBillURL(bill.user_id)}/${bill.id}/export`,
    {
      responseType: 'blob',
      params: { language, detail: detail ? 1 : 0 },
    }
  )
  const contentType = detail ? 'text/csv' : 'application/pdf'
  if (!response.data.type.startsWith(contentType)) {
    requireServerSuccess(JSON.parse(await response.data.text()))
    throw new Error('Customer billing request failed')
  }
  const url = URL.createObjectURL(response.data)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = `${bill.number}${detail ? '-usage.csv' : '.pdf'}`
  anchor.click()
  URL.revokeObjectURL(url)
}
