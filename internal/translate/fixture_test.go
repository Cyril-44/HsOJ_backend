package translate

import "context"

func New(workers int, apply func(context.Context, Job) error, load func(context.Context, *Task) (Job, error)) *Translator {
	return newTranslator(nil, workers, apply, load)
}
