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
import { zodResolver } from '@hookform/resolvers/zod'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate } from '@tanstack/react-router'
import { useState } from 'react'
import { useForm, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import z from 'zod'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { DatePicker } from '@/components/date-picker'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { SectionPageLayout } from '@/components/layout'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import {
  Field,
  FieldDescription,
  FieldError,
  FieldLabel,
} from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import dayjs from '@/lib/dayjs'
import { handleServerError } from '@/lib/handle-server-error'

import {
  buildBill,
  type BillDates,
  type BillingStatus,
  type CustomerBillDetail,
  type IssuedBillPeriod,
} from './api'
import { BillDetail } from './bill-detail'
import { BillBreadcrumb, PendingBillPayments } from './bill-page-parts'
import {
  availableBillPeriods,
  billDate,
  billingDates,
  shiftBillDate,
} from './format'
import {
  billDetailOptions,
  billingStatusOptions,
  customerBillKey,
  issuedBillPeriodsOptions,
  useBillingCustomerName,
} from './queries'

const dateFields = [
  ['start_date', 'Start date'],
  ['end_date', 'End date'],
] as const

const billDatesSchema = z
  .object({
    start_date: z.iso.date(),
    end_date: z.iso.date(),
    due_date: z.iso.date(),
  })
  .refine((dates) => dates.end_date >= dates.start_date, { path: ['end_date'] })
  .refine((dates) => dates.due_date >= dates.end_date, { path: ['due_date'] })

type Draft = { dates: BillDates; bill: CustomerBillDetail }

function calendarDate(day: string) {
  return day ? new Date(`${day}T12:00:00`) : undefined
}

export function CreateCustomerBill(props: { userID: number }) {
  const { t } = useTranslation()
  const status = useQuery(billingStatusOptions(props.userID))
  const periods = useQuery({
    ...issuedBillPeriodsOptions(props.userID),
    enabled: (status.data?.started_at ?? 0) > 0,
  })
  const customerName = useBillingCustomerName(props.userID)
  return (
    <SectionPageLayout>
      <SectionPageLayout.Breadcrumb>
        <BillBreadcrumb current={customerName} userID={props.userID} />
      </SectionPageLayout.Breadcrumb>
      <SectionPageLayout.Title>{t('Generate bill')}</SectionPageLayout.Title>
      <SectionPageLayout.Content>
        {status.isPending && <LoadingState />}
        {status.isError && <ErrorState onRetry={() => void status.refetch()} />}
        {status.data?.started_at === 0 && (
          <EmptyState
            title={t('Set a positive credit limit to start customer billing.')}
            action={
              <Button
                variant='outline'
                render={
                  <Link
                    to='/users/$userId/bills'
                    params={{ userId: String(props.userID) }}
                  />
                }
              >
                {t('Customer bills')}
              </Button>
            }
          />
        )}
        {status.data && status.data.started_at > 0 && (
          <>
            {periods.isPending && <LoadingState />}
            {periods.isError && (
              <ErrorState onRetry={() => void periods.refetch()} />
            )}
            {periods.data && !periods.isError && (
              <CreateBillForm
                key={props.userID}
                userID={props.userID}
                status={status.data}
                issuedPeriods={periods.data}
              />
            )}
          </>
        )}
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}

function CreateBillForm(props: {
  userID: number
  status: BillingStatus
  issuedPeriods: IssuedBillPeriod[]
}) {
  const { t } = useTranslation()
  const { userID, status } = props
  const client = useQueryClient()
  const navigate = useNavigate()
  const [draft, setDraft] = useState<Draft | null>(null)
  const [confirm, setConfirm] = useState(false)
  const defaults = billingDates()
  const enabledDay = billDate(status.started_at)
  const today = shiftBillDate(defaults.end_date, 1)
  const firstUnfinishedDay = enabledDay > today ? enabledDay : today
  const lastCalendarDay =
    defaults.end_date > enabledDay ? defaults.end_date : enabledDay
  const issued = props.issuedPeriods.map((period) => ({
    ...period,
    startDate: billDate(period.start),
    endDate: billDate(period.end - 1),
  }))
  const available = availableBillPeriods(enabledDay, defaults.end_date, issued)
  const latest = available.at(-1)
  const form = useForm<BillDates>({
    resolver: zodResolver(billDatesSchema),
    defaultValues: {
      ...defaults,
      start_date: latest?.startDate ?? '',
      end_date: latest?.endDate ?? '',
    },
  })
  const [startDate, endDate] = useWatch({
    control: form.control,
    name: ['start_date', 'end_date'],
  })
  const periodContaining = (day: string) =>
    available.find((period) => period.startDate <= day && period.endDate >= day)
  const allowedPeriod = periodContaining(startDate)
  function canPreviewRange(start: string, end: string) {
    const period = periodContaining(start)
    return !!period && end >= start && end <= period.endDate
  }
  const canPreview = canPreviewRange(startDate, endDate)
  const overlap =
    startDate &&
    issued.find(
      (period) =>
        period.endDate >= startDate &&
        period.startDate <= (endDate || startDate)
    )
  const calendarProps = {
    startMonth: calendarDate(enabledDay),
    endMonth: calendarDate(lastCalendarDay),
    today: calendarDate(today),
    modifiers: {
      issued: (date: Date) => {
        const day = dayjs(date).format('YYYY-MM-DD')
        return issued.some(
          (period) => period.startDate <= day && period.endDate >= day
        )
      },
    },
    modifiersClassNames: { issued: 'bg-muted/60 line-through' },
  }

  function refreshIssuedPeriods() {
    void client.invalidateQueries({
      queryKey: issuedBillPeriodsOptions(userID).queryKey,
    })
  }

  const preview = useMutation({
    mutationFn: (dates: BillDates) => buildBill(userID, dates, true),
    onSuccess: async (bill, dates) => {
      setDraft({ dates, bill })
      await client.invalidateQueries({
        queryKey: billingStatusOptions(userID).queryKey,
      })
    },
    onError: (error) => {
      refreshIssuedPeriods()
      handleServerError(error)
    },
    meta: { errorToast: false },
  })
  const issue = useMutation({
    mutationFn: (reviewed: Draft) =>
      buildBill(userID, reviewed.dates, false, reviewed.bill.revision),
    onSuccess: async (bill) => {
      setConfirm(false)
      await client.invalidateQueries({ queryKey: customerBillKey(userID) })
      client.setQueryData(billDetailOptions(userID, bill.id).queryKey, bill)
      await navigate({
        to: '/users/$userId/bills/$billId',
        params: { userId: String(userID), billId: String(bill.id) },
        replace: true,
      })
    },
    onError: (error) => {
      setConfirm(false)
      setDraft(null)
      refreshIssuedPeriods()
      handleServerError(error)
    },
    meta: { errorToast: false },
  })
  const busy = preview.isPending || issue.isPending
  const canIssue =
    canPreview &&
    !!draft?.bill.revision &&
    draft.bill.lines.length > 0 &&
    !status.payments_pending &&
    BigInt(status.pending_repayment_quota ?? 0) === 0n

  return (
    <div className='space-y-4'>
      <PendingBillPayments status={status} />
      <form
        className='space-y-4'
        onSubmit={form.handleSubmit((dates) => {
          if (!canPreviewRange(dates.start_date, dates.end_date)) return
          setDraft(null)
          preview.mutate(dates)
        })}
      >
        <div className='grid max-w-3xl gap-4 sm:grid-cols-3'>
          {dateFields.map(([field, label]) => (
            <Field key={field} data-invalid={!!form.formState.errors[field]}>
              <FieldLabel htmlFor={field}>{t(label)}</FieldLabel>
              <DatePicker
                selected={calendarDate(
                  field === 'start_date' ? startDate : endDate
                )}
                closeOnSelect
                triggerProps={{
                  id: field,
                  className: 'w-full',
                  disabled: busy || (field === 'end_date' && !allowedPeriod),
                  'aria-invalid': !!form.formState.errors[field] || !!overlap,
                }}
                calendarProps={{
                  ...calendarProps,
                  defaultMonth: calendarDate(
                    startDate || latest?.endDate || lastCalendarDay
                  ),
                  disabled: (date) => {
                    const day = dayjs(date).format('YYYY-MM-DD')
                    if (field === 'end_date') {
                      return (
                        !allowedPeriod ||
                        day < startDate ||
                        day > allowedPeriod.endDate
                      )
                    }
                    return !periodContaining(day)
                  },
                }}
                onSelect={(date) => {
                  const day = date ? dayjs(date).format('YYYY-MM-DD') : ''
                  form.setValue(field, day)
                  if (field === 'start_date') {
                    const period = periodContaining(day)
                    if (!period || endDate < day || endDate > period.endDate) {
                      form.setValue('end_date', '')
                    }
                  }
                  form.clearErrors(['start_date', 'end_date'])
                  setDraft(null)
                }}
              />
              {form.formState.errors[field] && (
                <FieldError>{t('Invalid customer bill period')}</FieldError>
              )}
            </Field>
          ))}
          <Field data-invalid={!!form.formState.errors.due_date}>
            <FieldLabel htmlFor='due_date'>{t('Due date')}</FieldLabel>
            <Input
              id='due_date'
              type='date'
              required
              min={today}
              disabled={busy}
              aria-invalid={!!form.formState.errors.due_date}
              {...form.register('due_date', { onChange: () => setDraft(null) })}
            />
            {form.formState.errors.due_date && (
              <FieldError>{t('Invalid customer bill period')}</FieldError>
            )}
          </Field>
        </div>
        <FieldDescription>
          {t('Dates use Beijing time and include the selected end date.')}
        </FieldDescription>
        {available.length === 0 && (
          <FieldDescription>
            {t(
              'No completed unbilled dates. Usage for {{date}} can be billed starting {{nextDate}}.',
              {
                date: firstUnfinishedDay,
                nextDate: shiftBillDate(firstUnfinishedDay, 1),
              }
            )}
          </FieldDescription>
        )}
        {overlap && (
          <FieldError>
            {t('The selected dates overlap an issued bill')}
          </FieldError>
        )}
        {issued.length > 0 && (
          <details className='text-sm'>
            <summary className='text-muted-foreground cursor-pointer'>
              {t('Issued bill periods (grayed out on the calendar)')}
            </summary>
            <ul className='mt-2 max-h-40 space-y-1 overflow-y-auto'>
              {issued.map((period) => (
                <li key={period.id}>
                  <Link
                    className='text-primary hover:underline'
                    to='/users/$userId/bills/$billId'
                    params={{
                      userId: String(userID),
                      billId: String(period.id),
                    }}
                  >
                    {period.startDate} – {period.endDate} · {period.number}
                  </Link>
                </li>
              ))}
            </ul>
          </details>
        )}
        <div className='flex flex-wrap gap-2'>
          <Button
            size='sm'
            type='submit'
            variant='outline'
            disabled={busy || !canPreview}
          >
            {t('Preview bill')}
          </Button>
          <Button
            size='sm'
            type='button'
            disabled={busy || !canIssue}
            onClick={() => setConfirm(true)}
          >
            {t('Issue bill')}
          </Button>
        </div>
      </form>
      {draft && <BillDetail bill={draft.bill} />}
      <ConfirmDialog
        open={confirm}
        onOpenChange={setConfirm}
        title={t('Issue bill')}
        desc={t(
          'Issuing saves these dates and amounts. Later payments and refunds appear on the issued bill.'
        )}
        disabled={!canIssue}
        isLoading={issue.isPending}
        handleConfirm={() => {
          if (draft && canIssue) issue.mutate(draft)
        }}
      />
    </div>
  )
}
