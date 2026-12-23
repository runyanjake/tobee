package agent

type Strategy interface {
	Name() string
	Handle(t *Turn)
}
