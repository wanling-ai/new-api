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
import { ChevronDown } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { StaticDataTable } from '@/components/data-table'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { toIntlLocale } from '@/i18n/languages'
import { handleServerError } from '@/lib/handle-server-error'
import { cn } from '@/lib/utils'

import { downloadBill, type CustomerBillDetail } from './api'
import {
  billDate,
  formatBillCNY,
  formatBilledConsumption,
  formatBillPayment,
} from './format'

export function BillDetail(props: { bill: CustomerBillDetail }) {
  const { t, i18n } = useTranslation()
  const [downloading, setDownloading] = useState(false)
  const bill = props.bill
  const paidInFull =
    !bill.payments_pending &&
    BigInt(bill.outstanding_quota) === 0n &&
    (BigInt(bill.repaid_quota) > 0n || Number(bill.repaid_cny) > 0)
  const number = new Intl.NumberFormat(toIntlLocale(i18n.language))
  const money = (quota: string | number, precision = 2): string =>
    formatBillCNY(quota, bill.cny_per_quota, precision)
  async function exportBill(detail: boolean): Promise<void> {
    setDownloading(true)
    try {
      await downloadBill(bill, i18n.language, detail)
    } catch (error) {
      handleServerError(error)
    } finally {
      setDownloading(false)
    }
  }

  return (
    <Card>
      <CardHeader className='gap-3'>
        <div className='flex flex-wrap items-start justify-between gap-2'>
          <div>
            <div className='flex flex-wrap items-center gap-2'>
              <CardTitle>{bill.number}</CardTitle>
              {paidInFull && (
                <StatusBadge variant='success' copyable={false}>
                  {t('Bill paid in full')}
                </StatusBadge>
              )}
            </div>
            <p className='text-muted-foreground mt-1 text-sm'>
              {bill.username} · {billDate(bill.start)} –{' '}
              {billDate(bill.end - 1)} · {t('Due date')}{' '}
              {billDate(bill.due - 1)}
              {' · '}
              {t('Issue date')} {billDate(bill.issued_at)}
            </p>
          </div>
          <div className='flex flex-wrap gap-2'>
            <Button
              type='button'
              variant='outline'
              size='sm'
              disabled={downloading}
              onClick={() => void exportBill(false)}
            >
              {t('Download bill')} (PDF)
            </Button>
            <Button
              type='button'
              variant='outline'
              size='sm'
              disabled={downloading}
              onClick={() => void exportBill(true)}
            >
              {t('Download usage details')} (CSV)
            </Button>
          </div>
        </div>
      </CardHeader>
      <CardContent className='space-y-6'>
        <div className='rounded-md border p-4'>
          <BillAmountGrid
            className='lg:grid-cols-3'
            amounts={[
              [t('Period consumption'), formatBilledConsumption(bill)],
              [t('Repaid to this bill'), formatBillPayment(bill.repaid_cny)],
              [
                t('Outstanding on this bill'),
                bill.payments_pending
                  ? t('Payment matching pending')
                  : formatBillPayment(bill.outstanding_cny),
              ],
            ]}
          />
        </div>
        {(BigInt(bill.adjustment_quota) !== 0n ||
          BigInt(bill.adjustment_credit_quota) !== 0n) && (
          <p className='text-sm'>
            {t('Adjustments after issue')}: {money(bill.adjustment_quota, 6)} ·{' '}
            {t('Credit used')}: {money(bill.adjustment_credit_quota, 6)}
          </p>
        )}
        <BillReconciliation bill={bill} />
        <StaticDataTable>
          <TableHeader>
            <TableRow>
              {[
                'Model',
                'Requests',
                'Input Tokens',
                'Output Tokens',
                'Cache Read',
                'Cache Write',
                'Images',
                'Seconds',
                'Amount',
              ].map((key) => (
                <TableHead key={key} className='whitespace-nowrap'>
                  {t(key)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {bill.lines.map((line) => (
              <TableRow key={line.model_name}>
                <TableCell className='font-medium'>{line.model_name}</TableCell>
                {(
                  [
                    'requests',
                    'input_tokens',
                    'output_tokens',
                    'cache_read',
                    'cache_write',
                    'images',
                    'seconds',
                  ] as const
                ).map((field) => (
                  <TableCell className='tabular-nums' key={field}>
                    {number.format(line[field])}
                  </TableCell>
                ))}
                <TableCell className='tabular-nums'>
                  {money(line.quota, 6)}
                </TableCell>
              </TableRow>
            ))}
            {bill.lines.length === 0 && (
              <TableRow>
                <TableCell colSpan={9}>
                  {t('No settled usage was found for the selected dates')}
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </StaticDataTable>
        {bill.payments.length > 0 && (
          <section aria-label={t('Bill payments')}>
            <h3 className='mb-2 font-medium'>{t('Bill payments')}</h3>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('Date')}</TableHead>
                  <TableHead>{t('Fund entry ID')}</TableHead>
                  <TableHead>{t('Source')}</TableHead>
                  <TableHead>{t('Applied amount')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {bill.payments.map((payment) => (
                  <TableRow key={payment.fund_entry_id}>
                    <TableCell>{billDate(payment.created_at)}</TableCell>
                    <TableCell>{payment.fund_entry_id}</TableCell>
                    <TableCell>
                      {payment.source === 'admin_cash'
                        ? t('Offline payment')
                        : t('Online payment')}
                    </TableCell>
                    <TableCell>
                      {formatBillPayment(payment.applied_cny)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </section>
        )}
      </CardContent>
    </Card>
  )
}

function BillAmountGrid(props: {
  amounts: [string, string][]
  className?: string
}) {
  return (
    <dl
      className={cn('grid grid-cols-2 gap-4 lg:grid-cols-4', props.className)}
    >
      {props.amounts.map(([label, amount]) => (
        <div key={label}>
          <dt className='text-muted-foreground text-sm'>{label}</dt>
          <dd className='font-medium tabular-nums'>{amount}</dd>
        </div>
      ))}
    </dl>
  )
}

function BillReconciliation(props: { bill: CustomerBillDetail }) {
  const { t } = useTranslation()
  const bill = props.bill
  const money = (quota: string | number, precision = 2) =>
    formatBillCNY(quota, bill.cny_per_quota, precision)
  const amounts: [string, string][] = [
    [t('Due at issue'), formatBillPayment(bill.due_at_issue_cny)],
    [t('Wallet used'), money(bill.totals.wallet_quota, 6)],
    [t('Credit used'), money(bill.totals.credit_quota, 6)],
  ]
  const carriedDebt = bill.carried_debt_quota ?? 0
  if (BigInt(carriedDebt) > 0n) {
    amounts.push([t('Prior unbilled debt'), money(carriedDebt)])
  }

  return (
    <Collapsible className='rounded-md border'>
      <CollapsibleTrigger className='group hover:bg-muted/50 flex w-full items-center gap-2 rounded-md px-4 py-3 text-left text-sm font-medium'>
        <ChevronDown
          className='text-muted-foreground size-4 -rotate-90 transition-transform group-data-[panel-open]:rotate-0'
          aria-hidden='true'
        />
        {t('Reconciliation details')}
      </CollapsibleTrigger>
      <CollapsibleContent className='space-y-3 border-t p-4'>
        <BillAmountGrid amounts={amounts} />
        <p className='text-muted-foreground text-sm'>
          {t('At issue')} · {t('Credit limit')}{' '}
          {money(bill.credit_limit_at_issue)} · {t('Available credit')}{' '}
          {money(bill.credit_available_at_issue)}
        </p>
      </CollapsibleContent>
    </Collapsible>
  )
}
